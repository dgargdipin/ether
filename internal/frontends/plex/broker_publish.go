package plex

import (
	"context"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Server) unmountRuntime(b frontend.Sessions) {
	if s == nil {
		return
	}
	if b != nil && s.broker() == b {
		s.usePlaybackBroker(nil)
	}
	s.releaseMountedPlayback()
}

// usePlaybackBroker attaches the shared session broker. Mounted Plex playback
// publishes through it. Timeline progress and stops are recorded only there.
func (s *Server) usePlaybackBroker(b frontend.Sessions) {
	if s == nil {
		return
	}
	s.bindMu.Lock()
	cur := s.loadRuntimeState()
	next := runtimeState{
		runtime:       cur.runtime,
		streamRuntime: cur.streamRuntime,
	}
	var act frontend.PlaybackActivityStore
	var enc SegmentedEncoder
	if b != nil {
		if rt, ok := b.(frontend.SessionRuntime); ok {
			if rt.HasBroker() {
				next.runtime = rt
				next.playbackBroker = b
				next.streamRuntime = rt
			} else {
				if next.runtime == nil || rt.PlaybackOwners() != nil {
					next.runtime = rt
				}
				next.playbackBroker = nil
			}
			act = rt.ActivityStore()
			enc = rt.SegmentedEncoder()
		} else {
			next.playbackBroker = b
		}
	}
	s.rtState.Store(&next)
	s.bindMu.Unlock()
	s.sessions.bind(act)
	if enc != nil {
		s.usePlexEncoder(enc)
	}
}

func (s *Server) brokerRuntime() frontend.SessionRuntime {
	b := s.broker()
	if b == nil {
		return nil
	}
	rt, _ := b.(frontend.SessionRuntime)
	return rt
}

func (s *Server) plexPlanRequest(pr *Request, p *playRequest) frontend.PlanRequest {
	device := frontend.Device{ID: pr.ClientID, Client: pr.Product, Product: pr.Product, Version: pr.Version, Platform: pr.Platform, DeviceName: pr.Device, Language: pr.Language}
	caps := p.caps
	if caps.ClientID == "" {
		caps.ClientID = pr.ClientID
	}
	var allowTranscoding *bool
	if p.refuseConversion {
		allowed := false
		allowTranscoding = &allowed
	}
	return frontend.PlanRequest{
		Viewer: pr.User, Device: device, Protocol: "plex", Item: p.key, Caps: caps,
		Intent: frontend.PlayIntent{
			Options: p.opts, PlaybackID: pr.SessionID, ClientSessionID: p.sessionID, AllowTranscoding: allowTranscoding,
			Hints: &frontend.PlayHints{
				// Plex resolves positional Media indexes against the issued list
				// inside admission. The broker receives the resolved source.
				ManualSubtitle: p.manualSubtitle,
				Collection:     p.collection, PartReleaseID: p.partReleaseID,
				AudioSelection: p.audioSel, SubtitleSelection: p.subSel, SubtitleSet: p.subSet, SubtitleStream: p.subStream,
			},
		},
	}
}

// replayPlay is a repeated start of a decision the plan already made.
// The stored caps and options are the inputs of that decision.
func replayPlay(p playRequest, entry *transcodeEntry) *playRequest {
	if entry == nil {
		return &p
	}
	p.caps = entry.caps
	p.opts = entry.opts
	p.protocol = entry.requested.protocol
	p.mde = entry.requested.mde
	p.manualSubtitle = entry.requested.manualSubtitle
	if pos := entryAudioPosition(entry); pos >= 0 {
		st := entry.info.Streams[pos]
		p.audioSel, p.audioStream = pos, &st
	}
	if entry.subtitle >= 0 && entry.subtitle < len(entry.info.Streams) && entry.info.Streams[entry.subtitle].Type == "subtitle" {
		st := entry.info.Streams[entry.subtitle]
		p.subSel, p.subSet, p.subStream = entry.subtitle, true, &st
	} else if entry.requested.subSet {
		p.subSel, p.subSet, p.subStream = -1, true, nil
	}
	return &p
}

func (s *Server) plexAccess(pr *Request) frontend.SessionAccess {
	return frontend.SessionAccess{Viewer: pr.User, Device: frontend.Device{ID: pr.ClientID}, Protocol: "plex"}
}

// openPlexPlan runs version and track resolution inside Plan, then publishes
// the decision Plan made. The adapter renders that decision.
func (s *Server) openPlexPlan(ctx context.Context, pr *Request, p *playRequest, admit func(context.Context) (frontend.PlanAdmission, error)) (frontend.Decision, error) {
	b := s.broker()
	if s == nil || b == nil || pr == nil || pr.User == nil || p == nil || p.sessionID == "" || admit == nil {
		return frontend.Decision{}, frontend.ErrNotAvailable
	}
	ctx = frontend.WithPlanAdmission(ctx, admit)
	plan, err := b.Plan(ctx, s.plexPlanRequest(pr, p))
	if err != nil {
		return frontend.Decision{}, fmt.Errorf("Plex broker plan: %w", err)
	}
	_, err = b.Open(ctx, frontend.OpenRequest{Protocol: "plex", PlanID: plan.ID, Viewer: pr.User, Device: frontend.Device{ID: pr.ClientID, Client: pr.Product, Product: pr.Product, Version: pr.Version, Platform: pr.Platform, DeviceName: pr.Device, Language: pr.Language}})
	if err != nil {
		return frontend.Decision{}, fmt.Errorf("Plex broker open: %w", err)
	}
	return plan.Decision, nil
}

// preferAndroidSurroundRemux preserves the audio fallback for unverified
// sources when the Android streaming player cannot copy the selected surround
// track. Verified files can use the device's original-file decoder.
func (p *playRequest) preferAndroidSurroundRemux(pr *Request, ps *frontend.PlaySession) bool {
	if !p.mde || !plexAndroidClient(pr) || !onDemandSession(ps) || ps.Resolution.HealthVerified {
		return false
	}
	audio := selectedAudioStream(ps.Info, frontend.Decision{AudioStream: p.opts.AudioStream})
	return audio != nil && frontend.IsSurroundAudioCodec(audio.Codec) && !frontend.SegmentedAudioCopyOK(p.caps, audio.Codec)
}

// publishBrokerPlayback plans a source that is already open.
func (s *Server) publishBrokerPlayback(ctx context.Context, pr *Request, p *playRequest, ps *frontend.PlaySession) (frontend.Decision, error) {
	if ps == nil {
		return frontend.Decision{}, frontend.ErrNotAvailable
	}
	return s.openPlexPlan(ctx, pr, p, func(context.Context) (frontend.PlanAdmission, error) {
		return frontend.PlanAdmission{
			Source: ps, Media: ps.Info, Caps: p.caps, Options: p.opts, PreferRemux: p.preferAndroidSurroundRemux(pr, ps), Protocol: p.protocol,
			RemoteMaxBitrateKbps: 0,
		}, nil
	})
}

func (s *Server) notePlexEncoder(id string, format frontend.StreamFormat, dec frontend.Decision, offset time.Duration) {
	if rt := s.brokerRuntime(); rt != nil {
		rt.NotePlexEncoder(id, format, dec, offset)
	}
}

func (s *Server) notePlexStartOffset(playID string, offset time.Duration) {
	if recorder, ok := s.playback().(frontend.PlaybackStartOffsetRecorder); ok {
		recorder.NotePlaybackStartOffset(playID, offset)
	}
}

func (s *Server) reportBrokerTimeline(ctx context.Context, pr *Request, key frontend.RatingKey, offset, duration time.Duration, state, transcodeID string, startupStall ...bool) bool {
	rt := s.brokerRuntime()
	if rt == nil || pr == nil || pr.User == nil || key == 0 {
		return false
	}
	access := s.plexAccess(pr)
	access.Item = key
	timeline := frontend.Timeline{PlaybackID: pr.SessionID, Position: offset, Duration: duration, State: state, StartupStalled: len(startupStall) > 0 && startupStall[0], SuppressWatch: suppressTimelineWatch(ctx)}
	id, err := rt.PlexSessionForPlayback(ctx, access, key, pr.SessionID, transcodeID)
	if (err != nil || id == "") && s.playback() != nil {
		if ps, ok := s.playback().SessionFor(pr.User.ID, pr.ClientID, key); ok && ps != nil {
			if sid, serr := rt.PlexSessionForSource(ctx, access, key, ps.ID); serr == nil && sid != "" {
				id = sid
			}
		}
	}
	if id == "" && state != "buffering" && state != "stopped" {
		id = s.adoptBrokerTimeline(ctx, pr, key)
	}
	if id != "" {
		b := s.broker()
		return b != nil && b.Report(ctx, access, id, timeline) == nil
	}
	return rt.ReportProgress(ctx, access, key, timeline) == nil
}

// adoptBrokerTimeline publishes a source the client is already playing when
// no broker session exists for this viewer and item. A mismatched playback
// header does not open a second session.
func (s *Server) adoptBrokerTimeline(ctx context.Context, pr *Request, key frontend.RatingKey) string {
	if s.playback() == nil || pr == nil || pr.User == nil {
		return ""
	}
	if rt := s.brokerRuntime(); rt != nil {
		if id, err := rt.PlexSessionForPlayback(ctx, s.plexAccess(pr), key, "", ""); err == nil && id != "" {
			return ""
		}
	}
	ps, ok := s.playback().SessionFor(pr.User.ID, pr.ClientID, key)
	if !ok || ps == nil {
		return ""
	}
	sessionID := pr.SessionID
	if sessionID == "" {
		sessionID = pr.ClientID + "-" + key.String()
	}
	sessionID = sanitizeSessionID(sessionID)
	if sessionID == "" {
		return ""
	}
	caps := s.declaredCaps(pr)
	if caps.ClientID == "" {
		caps.ClientID = pr.ClientID
	}
	play := playRequest{key: key, caps: caps, sessionID: sessionID, audioSel: -1, subSel: -1}
	play.opts.DirectPlay = true
	play.opts.DirectStream = true
	if _, err := s.publishBrokerPlayback(ctx, pr, &play, ps); err != nil {
		s.log.Info("timeline broker adopt failed", "key", key, "err", err)
		return ""
	}
	return sessionID
}

func (s *Server) recordManualSubtitle(ctx context.Context, viewer int64, key frontend.RatingKey, manual bool) error {
	if rt := s.brokerRuntime(); rt != nil {
		return rt.RecordAuthorizedSubtitleIntent(ctx, viewer, key, manual)
	}
	return nil
}
