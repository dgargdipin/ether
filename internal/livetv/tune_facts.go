package livetv

import (
	"context"
	"reflect"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type tuneFacts struct {
	Key  string         `json:"key"`
	Info core.MediaInfo `json:"info"`
	GOP  time.Duration  `json:"gop,omitempty"`
	At   time.Time      `json:"at"`
}

const tuneFactsLifetime = 24 * time.Hour

func tuneFactsKey(ss *session) string {
	return stableID(ss.info.Channel.ID, providerInputKey(ss.inputURL, ss.inputHeaders, ss.inputSource.Headers))
}

func (s *Service) lastTuneFacts(ss *session) *tuneFacts {
	history, _ := s.sourceHistory(ss.info.Channel.ID, ss.inputSource)
	facts := history.TuneFacts
	if facts == nil || facts.Key != tuneFactsKey(ss) || s.o.Now().Sub(facts.At) >= tuneFactsLifetime {
		return nil
	}
	return facts
}

func (s *Service) rememberTuneFacts(ss *session) {
	info := ss.info.MediaInfo
	if ss.ephemeral || ss.inputSource.ID == "" || info == nil || info.Video() == nil || info.Container != "mpegts" {
		return
	}
	for _, track := range info.Streams {
		if track.External || track.ExternalURL != "" {
			return
		}
	}
	gop := s.tuneSourceGOP(ss)
	key := tuneFactsKey(ss)
	s.history.update(ss.info.Channel.ID, ss.inputSource, func(h *SourceHistory) {
		h.TuneFacts = &tuneFacts{Key: key, Info: *info, GOP: max(gop, h.MaxKeyframeGap()), At: s.o.Now()}
	})
}

func (s *Service) tuneSourceGOP(ss *session) time.Duration {
	g := s.sessionGrant(ss)
	if g == nil && ss.owned != nil && ss.owned.relay != nil {
		g = s.sessionGrant(ss.owned.relay.sess.Load())
	}
	if g == nil || g.rootURL() != ss.inputURL {
		return 0
	}
	g.mu.Lock()
	tap := g.tap
	g.mu.Unlock()
	if tap == nil {
		return 0
	}
	tap.mu.Lock()
	defer tap.mu.Unlock()
	if tap.ts == nil {
		return 0
	}
	return tap.ts.maxGap
}

func sameTuneStreams(cached, fresh *core.MediaInfo) bool {
	if fresh == nil || fresh.Container != cached.Container {
		return false
	}
	// The container/stream rates are sample averages. Keep all codec,
	// stream mapping, resolution, colour and audio layout fields in scope.
	return slices.EqualFunc(cached.Streams, fresh.Streams, func(a, b core.StreamInfo) bool {
		a.BitrateKbps, b.BitrateKbps = 0, 0
		return reflect.DeepEqual(a, b)
	})
}

// startFromTuneFacts overlaps relay preparation and fresh codec verification.
// A verification grant pins the same admitted TS tap while the relay takes
// ownership of its original grant. It can become the fallback's input if
// the cached decision was wrong, without reopening the provider connection.
func (s *Service) startFromTuneFacts(ctx, probeCtx context.Context, ss *session, facts *tuneFacts, deferSilent bool) (bool, error) {
	g := s.sessionGrant(ss)
	dec, _, steady := s.relayPlan(ss, facts.Info)
	if g == nil || g.login != nil || g.policy.pluginID != "" || steady {
		return false, nil
	}
	check := &session{
		info: ss.info, caps: ss.caps, user: ss.user, ctx: ss.ctx, copyFirst: ss.copyFirst,
		inputURL: ss.inputURL, inputSource: ss.inputSource, inputHeaders: ss.inputHeaders,
	}
	if err := s.grantInputForContext(ctx, check, check.inputSource, check.inputHeaders, g.steady, g.lead); err != nil {
		return false, nil
	}
	defer s.revokeInput(check)
	s.markInputPaced(check)
	s.retainProbedTap(ss, check)
	checkGrant := s.sessionGrant(check)
	if checkGrant == nil {
		return false, nil
	}
	checkGrant.mu.Lock()
	pinned := checkGrant.tap != nil
	checkGrant.mu.Unlock()
	if !pinned {
		return false, nil
	}
	input, err := s.relayInput(check)
	if err != nil {
		return false, nil
	}
	result := make(chan probeResult, 1)
	verifyCtx, cancel := context.WithCancel(probeCtx)
	defer cancel()
	go func() {
		info, err := s.probeLiveUncached(verifyCtx, input)
		result <- probeResult{info, err}
	}()

	// Choose Vela's fMP4 producer after verification so a stale copy
	// decision cannot start a pipeline with an init section we must replace.
	verifyFirst := ss.caps.Protocol == "vela" && dec.Container == transcode.ContainerFMP4
	var startErr error
	if !verifyFirst && (!deferSilent || liveInputHasAudio(&facts.Info)) {
		ss.info.MediaInfo = &facts.Info
		startErr = s.startIPTVRelay(ctx, ss, facts.Info)
	}
	info, err := s.takeEarlyProbe(verifyCtx, check, result)
	if err != nil {
		return true, Diagnose("probe", err)
	}
	match := sameTuneStreams(&facts.Info, info)
	s.sessionLog(ss).Debug("live tune facts verified", "match", match, "copy", dec.VideoCopy, "observed_gop", facts.GOP)
	if info == nil || info.Video() == nil {
		return true, &TuneError{Code: "no_video", Stage: "probe", cause: core.ErrNotAvailable}
	}
	if deferSilent && !liveInputHasAudio(info) {
		return true, errSilentInput
	}
	captured := *info
	captured.Duration = 0
	ss.info.MediaInfo = &captured
	if verifyFirst {
		return true, s.startIPTVRelay(ctx, ss, captured)
	}
	if ss.owned != nil && startErr == nil && match {
		return true, nil
	}

	// Publish neither the invalid playlist nor its output facts. The
	// verification grant already holds the provider slot and input tap.
	ss.owned.close()
	ss.owned, ss.relayInfo = nil, nil
	s.revokeInput(ss)
	s.inputRelay.releaseGrant(s.transferInput(check, ss))
	return true, s.startIPTVRelay(ctx, ss, captured)
}
