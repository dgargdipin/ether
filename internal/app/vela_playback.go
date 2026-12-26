package app

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/sessions"
)

func (a *App) velaPlaybackReader(broker *sessions.Broker) func(context.Context, *frontend.Viewer) []frontend.VelaPlayback {
	now := a.fixtureClock()
	if now == nil {
		now = time.Now
	}
	return func(ctx context.Context, viewer *frontend.Viewer) []frontend.VelaPlayback {
		if viewer == nil || viewer.ID <= 0 {
			return nil
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		bindings, err := broker.VelaPlaybackBindings(ctx, viewer)
		if err != nil {
			a.log.WarnContext(ctx, "read Vela playback bindings", "err", err)
		}
		sources := a.frontendActivitySessions(ctx)
		return projectVelaPlayback(viewer, now(), bindings, sources)
	}
}

func projectVelaPlayback(viewer *frontend.Viewer, now time.Time, bindings []sessions.VelaPlaybackBinding, sources []*core.PlaySession) []frontend.VelaPlayback {
	active := make(map[string]*core.PlaySession)
	for _, ps := range sources {
		if ps == nil || ps.Client.Protocol != "vela" || ps.PreparedOnly || liveProgrammeSource(ps) ||
			(!(viewer.IsOwner && !viewer.Delegated) && ps.UserID != viewer.ID) {
			continue
		}
		state := core.PlaySessionLiveness(ps)
		if live := ps.VelaLive; live != nil {
			if live.State == "paused" && now.Sub(live.LastAction) >= core.AwaySessionThreshold {
				continue
			}
			if state == core.SessionLivenessOpen && live.State == "paused" && ps.BytesServed > 0 {
				state = core.SessionLivenessPaused
			}
			copy := *ps
			if live.State != "" {
				ms := live.Position.Milliseconds()
				copy.ViewOffset, copy.ViewerState, copy.LastActionAt = &ms, live.State, live.LastAction
			}
			if live.State == "paused" && (state == core.SessionLivenessPlaying || state == core.SessionLivenessPaused) {
				copy.Liveness = core.SessionLivenessPaused
			}
			if copy.LiveChannel == nil {
				copy.LiveChannel = live.Channel
			}
			ps = &copy
			if live.SessionID != "" {
				bindings = append(bindings, sessions.VelaPlaybackBinding{
					SessionID: live.SessionID, SourceID: ps.ID, DeviceID: live.DeviceID,
					ViewerID: ps.UserID, StartedAt: ps.StartedAt,
				})
			}
		}
		if state == core.SessionLivenessPlaying || state == core.SessionLivenessPaused {
			active[ps.ID] = ps
		}
	}
	// If two bindings briefly refer to one source, use the latest one.
	slices.SortFunc(bindings, func(a, b sessions.VelaPlaybackBinding) int {
		if cmp := b.StartedAt.Compare(a.StartedAt); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.SessionID, b.SessionID)
	})
	seen := make(map[string]bool)
	seenSessions := make(map[string]bool)
	var out []frontend.VelaPlayback
	for _, b := range bindings {
		ps := active[b.SourceID]
		if ps == nil || b.SessionID == "" || b.DeviceID == "" || ps.UserID != b.ViewerID || seen[ps.ID] || seenSessions[b.SessionID] {
			continue
		}
		if ps.LiveChannel == nil {
			if b.Item == 0 || ps.Key != b.Item {
				continue
			}
		} else if b.Item != 0 || (b.Channel != "" && ps.LiveChannel.ID != b.Channel) {
			continue
		}
		seen[ps.ID], seenSessions[b.SessionID] = true, true
		out = append(out, frontend.VelaPlayback{SessionID: b.SessionID, DeviceID: b.DeviceID, Playback: ps})
	}
	return out
}

func (a *App) publishVelaDirectLiveEvent(ctx context.Context, kind string, source *core.PlaySession) {
	if a.sessionEvents == nil {
		return
	}
	live := source.VelaLive
	session := &frontend.Session{
		ID: live.SessionID, Protocol: "vela", ViewerID: source.UserID, Channel: live.Channel.ID, StartedAt: source.StartedAt,
		Device: core.Device{ID: live.DeviceID, Product: "Vela", DeviceName: cmp.Or(source.Client.DeviceName, source.Client.Device), Platform: source.Client.Platform, Version: source.Client.Version},
	}
	event := frontend.Event{Type: kind, ViewerID: source.UserID, SessionID: session.ID, Session: session, PlaybackID: source.ID}
	if kind == "SessionUpdated" {
		event.Timeline = &frontend.Timeline{State: live.State, Position: live.Position, Sequence: live.Sequence}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := a.sessionEvents.Publish(ctx, event); err != nil {
		a.log.Warn("publish Vela Live TV event", "err", err)
	}
}
