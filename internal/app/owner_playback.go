package app

import (
	"context"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/playback"
)

// Owner status presents one row per viewer, including passthrough IPTV.
// Programme sources stay private to the playout service.
type ownerPlayback struct {
	core.Playback
	app *App
}

func (p ownerPlayback) Sessions() []*core.PlaySession {
	out := p.localSessions()
	// Other cluster nodes' streams (nil on a standalone server).
	if p.app != nil && p.app.playback != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		for _, s := range p.app.playback.RemoteSessions(ctx) {
			if core.SessionVisible(s) {
				out = append(out, s)
			}
		}
		cancel()
	}
	return out
}

// activeSessions returns only actively playing sessions under the shared
// liveness rule (excluding paused, starting/abandoned, idle, and stopped).
func (p ownerPlayback) activeSessions() []*core.PlaySession {
	all := p.Sessions()
	out := make([]*core.PlaySession, 0, len(all))
	for _, s := range all {
		if core.SessionActiveStream(s) && !liveProgrammeSource(s) {
			out = append(out, s)
		}
	}
	return out
}

// activeLocalSessions returns this node's actively playing sessions only.
func (p ownerPlayback) activeLocalSessions() []*core.PlaySession {
	all := p.localSessions()
	out := make([]*core.PlaySession, 0, len(all))
	for _, s := range all {
		if core.SessionActiveStream(s) && !liveProgrammeSource(s) {
			out = append(out, s)
		}
	}
	return out
}

// localSessions is this node's share of Sessions: in-memory snapshots only,
// no cluster calls, so the console stream can watch it cheaply. Both Overview
// and Activity use the same liveness filter.
func (p ownerPlayback) localSessions() []*core.PlaySession {
	var live []*core.PlaySession
	backends := []core.Playback{p.Playback}
	if p.app != nil {
		if p.app.livetv != nil {
			live = p.app.livetv.ViewingSessions()
		}
		if p.app.brokerPlayback != nil {
			backends = append(backends, p.app.brokerPlayback)
		}
		if p.app.spikeLibrary != nil {
			backends = append(backends, p.app.spikeLibrary.Playback())
		}
	}

	var rows []*core.PlaySession
	seen := make(map[string]int)
	add := func(s *core.PlaySession) {
		if s == nil {
			return
		}
		if i, exists := seen[s.ID]; exists {
			if core.SessionActiveStream(s) && !core.SessionActiveStream(rows[i]) {
				rows[i] = s
			}
			return
		}
		seen[s.ID] = len(rows)
		rows = append(rows, s)
	}
	encoderOwner := make(map[string]string)
	liveIDs := make(map[string]bool, len(live))
	for _, s := range live {
		add(s)
		liveIDs[s.ID] = true
		for _, id := range s.DeliveryEncoderIDs {
			encoderOwner[id] = s.ID
		}
	}
	if p.app != nil && p.app.frontends != nil && p.app.frontends.broker != nil {
		for _, s := range p.app.frontends.broker.ShortMediaSessions() {
			add(s)
		}
	}
	for _, backend := range backends {
		var snapshots []*core.PlaySession
		if manager, ok := backend.(*playback.Manager); ok {
			if manager != nil {
				snapshots = manager.ActivitySessions()
			}
		} else if backend != nil {
			snapshots = backend.Sessions()
		}
		for _, s := range snapshots {
			if s != nil && liveIDs[s.PlaybackGroup] {
				i := seen[s.PlaybackGroup]
				if core.SessionActiveStream(s) && !liveProgrammeSource(s) && !core.SessionActiveStream(rows[i]) {
					row := *rows[i]
					row.Liveness = core.SessionLivenessPlaying
					rows[i] = &row
				}
				continue
			}
			add(s)
		}
	}
	if p.app != nil && p.app.transcoder != nil {
		for _, enc := range p.app.transcoder.ActiveMediaSessions() {
			id := enc.ID
			if ownerID := encoderOwner[id]; ownerID != "" {
				id = ownerID
			} else if enc.ActivitySourceID != "" {
				id = enc.ActivitySourceID
			} else if f := p.app.frontends; f != nil && f.broker != nil {
				if source := f.broker.EncoderPlayback(id); source != nil {
					id = source.ID
				}
			}
			if i, ok := seen[id]; ok {
				source := rows[i]
				if !core.SessionPaused(source) && !core.SessionActiveStream(source) {
					row := *source
					row.PreparedOnly = false
					row.Liveness = core.SessionLivenessPlaying
					row.Encoder = enc.Encoder
					row.Decision = enc.Decision
					row.DecisionVideoCopy, row.DecisionAudioCopy = enc.DecisionVideoCopy, enc.DecisionAudioCopy
					rows[i] = &row
				}
				continue
			}
			// A bare encoder can be a cluster worker or a retired input. Only
			// standalone clips supply their own playback identity.
			if enc.Key != 0 && enc.TitleName != "" && enc.UserID != 0 {
				add(enc)
			}
		}
	}
	out := make([]*core.PlaySession, 0, len(rows))
	for _, s := range rows {
		if core.SessionVisible(s) {
			out = append(out, s)
		}
	}
	return out
}

// The programme's input is visible when it holds a slot of its own, but
// restart gating tracks viewers rather than the broadcast decoder.
func liveProgrammeSource(s *core.PlaySession) bool {
	return strings.HasPrefix(s.ClientID, "channel-input/") || strings.HasPrefix(s.Client.ClientID, "channel-input/")
}

func (p ownerPlayback) Session(id string) (*core.PlaySession, bool) {
	for _, s := range p.Sessions() {
		if s.ID == id {
			return s, true
		}
	}
	return nil, false
}

const ownerStopMessage = "The server owner has ended this stream."

func (a *App) stopOwnerSession(id string) error {
	return a.terminateSession(context.Background(), id, "owner", "owner_stopped", ownerStopMessage)
}

// stopOwnerSessionWithReason stops a session with a custom client-visible
// message (Flows' playback.stop_session action, Plex terminate). It shares
// terminateSession's single stop path, so playback.session.terminated fires
// exactly once.
func (a *App) stopOwnerSessionWithReason(ctx context.Context, id, reason string) error {
	if strings.TrimSpace(reason) == "" {
		reason = ownerStopMessage
	}
	return a.terminateSession(ctx, id, "owner", "owner_stopped", reason)
}

func (a *App) terminateSession(ctx context.Context, id, actor, reason, message string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var viewerID int64
	if ps, ok := (ownerPlayback{Playback: a.playback, app: a}).Session(id); ok && ps != nil {
		viewerID = ps.UserID
	}
	if a.frontends != nil {
		a.frontends.noteOwnerStop(id, message)
		if a.frontends.broker != nil {
			a.frontends.broker.StopPlayback(ctx, id)
		}
	}
	var stopErr error
	stoppedLive := false
	if a.livetv != nil {
		for _, s := range a.livetv.ViewingSessions() {
			if s.ID == id {
				stopErr = a.livetv.Stop(ctx, id, &core.User{IsOwner: true})
				stoppedLive = true
				break
			}
		}
	}
	if !stoppedLive {
		// Broker retirement can leave the source on the owner list. The named
		// session still has to stop.
		if a.brokerPlayback != nil {
			a.brokerPlayback.Stop(id)
		}
		if a.spikeLibrary != nil {
			a.spikeLibrary.Playback().Stop(id)
		}
		if a.playback != nil {
			a.playback.Stop(id)
		}
		if a.transcoder != nil {
			a.transcoder.Stop(id)
		}
	}
	a.publishEvent(
		events.EventPlaybackSessionTerminated,
		events.PlaybackSessionTerminatedPayload{
			SessionID: id,
			PlayID:    id,
			ViewerID:  viewerID,
			Actor:     actor,
			Reason:    reason,
			Message:   message,
		},
		events.WithCorrelation(events.Correlation{
			SessionID: id,
			PlayID:    id,
			ViewerID:  viewerID,
		}),
	)
	return stopErr
}
