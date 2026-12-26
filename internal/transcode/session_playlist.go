package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ResumeHLSStart reuses a published seek opening and wakes its run if the
// encoder was throttled before the client reached the first fragment.
func (s *Session) ResumeHLSStart() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.cur
	// SwapInput can change the encoder's source before playback publishes it.
	if !s.followsHLSRequestsLocked() || s.closed || s.PlaybackStopped() || s.startupFailed || s.inputFailed ||
		s.inputRecoveryPending || s.replacementInput || r == nil || r.finished || r.stopped ||
		!s.segmentPublishedLocked(r.track, r.startSeg) {
		return false
	}
	playhead := s.encoderPlayheadLocked()
	if !r.paused {
		// A canceled seek GET can leave the encoder running. Its published
		// opening can also answer the retry without reopening the source.
		return r.startSeg == playhead && r.startSeg != s.startupSegment
	}
	if r.startSeg < playhead {
		return false
	}
	s.reqSeq++
	s.movedBy = s.reqSeq
	s.confirmPlayheadLocked(r.startSeg, s.reqSeq, true)
	s.throttleLocked()
	s.broadcastLocked()
	return true
}

// WaitHLSHeaderRecovery lets the master route reuse the active encoder
// instead of opening another source while its rendition is being replaced.
func (s *Session) WaitHLSHeaderRecovery(ctx context.Context) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.inputRecoveryPending {
		return false, nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, s.mediaPublicationWaitLocked())
	defer cancel()
	return true, s.waitHLSHeaderRecoveryLocked(waitCtx)
}

// waitHLSHeaderRecoveryLocked waits with the caller's deadline and returns
// with the session lock held, so publication cannot race another failed swap.
func (s *Session) waitHLSHeaderRecoveryLocked(ctx context.Context) error {
	for s.inputRecoveryPending {
		if s.closed && !s.startupFailed && s.fixedVelaQuality() {
			return errStartInterrupted
		}
		if s.closed || s.startupFailed {
			return errInputExhausted
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
		s.mu.Lock()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

// ServePlaylist implements core.HLSSession: the full-length VOD playlist
// (the MPD for DASH sessions).
func (s *Session) ServePlaylist(w http.ResponseWriter, r *http.Request) {
	s.servePlaylist(w, r, false)
}

// ServeRelayPlaylist preserves startup errors for the in-process live relay.
// The response body still carries only the public playlist or a plain error.
func (s *Session) ServeRelayPlaylist(w http.ResponseWriter, r *http.Request) error {
	return s.servePlaylist(w, r, false)
}

// ServeArchiveEventPlaylist lists the available prefix of a start-over range.
func (s *Session) ServeArchiveEventPlaylist(w http.ResponseWriter, r *http.Request) {
	s.servePlaylist(w, r, true)
}

func (s *Session) servePlaylist(w http.ResponseWriter, r *http.Request, growing bool) error {
	if s.rejectRetiredRepresentation(w) {
		return core.ErrSourceChanged
	}
	if s.isDASH() {
		s.ServeManifest(w, r)
		return nil
	}
	if !s.allowsFixedVelaTrack(0) {
		s.writeMediaStartError(w, "playlist", 0, InitSegment, errStartInterrupted)
		return errStartInterrupted
	}
	started := time.Now()
	s.TouchPlaylist()
	if err := s.awaitLiveTarget(r.Context(), 0); err != nil {
		message := "live playlist unavailable"
		if s.measuredArchive {
			message = http.StatusText(http.StatusServiceUnavailable)
		}
		http.Error(w, message, http.StatusServiceUnavailable)
		return err
	}
	s.mu.Lock()
	if s.inputRecoveryPending {
		waitCtx, cancel := context.WithTimeout(r.Context(), s.mediaPublicationWaitLocked())
		err := s.waitHLSHeaderRecoveryLocked(waitCtx)
		cancel()
		if err != nil {
			s.mu.Unlock()
			s.writeMediaWaitError(w, "playlist", 0, InitSegment, err)
			return err
		}
	}
	if s.closed {
		s.mu.Unlock()
		if s.fixedVelaQuality() {
			// The broker can resolve the same playlist URL against the
			// replacement on the next request.
			s.writeMediaStartError(w, "playlist", 0, InitSegment, errStartInterrupted)
			return errStartInterrupted
		}
		http.Error(w, "session closed", http.StatusGone)
		return nil
	}
	s.promoteMatroskaPlaylistLocked(r.Context())
	var body []byte
	if s.measuredArchive {
		if s.inputFailed {
			s.mu.Unlock()
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return nil
		}
		body = s.archivePlaylistLocked()
	} else if growing && s.archiveInput && s.plan != nil {
		listed := s.listedLocked(0)
		body = planPlaylist(s.plan, s.plan.TargetDuration(), s.container, s.segName, s.playlistBoundaryLocked(0), true, listed == s.total, listed, false)
	} else {
		body = s.renderPlaylistLocked(0)
	}
	s.notePlaylistLocked(0, body)
	if s.androidMatroskaHLS && s.container == ContainerMatroska {
		// Match PMS 1.42.2's Android segmented-Matroska playlist contract
		// (rex subtitles_s1422.json). Its native player keeps a single init.
		body = bytes.ReplaceAll(body, []byte("#EXT-X-PLAYLIST-TYPE:VOD\n"), nil)
		body = bytes.ReplaceAll(body, []byte("#EXT-X-INDEPENDENT-SEGMENTS\n"), nil)
		body = bytes.Replace(body, []byte("#EXT-X-MEDIA-SEQUENCE:"), []byte("#EXT-X-ALLOW-CACHE:NO\n#EXT-X-MEDIA-SEQUENCE:"), 1)
	}
	if r.Method == http.MethodGet {
		s.noteAdvertisedSegmentsLocked(0, body)
		s.noteStartupManifestLocked("hls", started, len(body))
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-cache")
	if r.Method == http.MethodHead {
		return nil
	}
	_, _ = w.Write(body)
	return nil
}

func (s *Session) noteAdvertisedSegmentsLocked(track int, body []byte) {
	if s.liveInput && !s.measuredArchive {
		return // a sliding live playlist does not start at segment zero
	}
	for len(s.advertisedEnds) <= track {
		s.advertisedEnds = append(s.advertisedEnds, 0)
	}
	s.advertisedEnds[track] = max(s.advertisedEnds[track], bytes.Count(body, []byte("#EXTINF:")))
}

func (s *Session) span() time.Duration {
	d := s.info.Duration - s.base
	if d < 0 {
		return 0
	}
	return d
}

// renderPlaylistLocked renders track t's media playlist from the plan.
// The primary track's VOD playlist is cached until the plan changes ahead
// of the player (spike governor) or SwapInput. Known-duration sessions
// always serve VOD with EXT-X-ENDLIST from the first request: an EVENT
// playlist without EXT-X-ENDLIST causes RFC 8216 §6.3.3 players (notably
// AVPlayer on Apple TV) to start three segments from the end as a live edge.
func (s *Session) renderPlaylistLocked(t int) []byte {
	if s.measuredMKV {
		body := s.measuredMatroskaPlaylistLocked()
		name := initSegmentName(s.container)
		return bytes.ReplaceAll(body, []byte(`URI="`+name+`"`), []byte(`URI="`+s.scopeMediaName(name)+`"`))
	}
	independent := !s.requireIndependentProof || s.segmentsIndependent
	boundary := s.playlistBoundaryLocked(t)
	if s.liveInput && s.total == 0 && !s.isDASH() {
		return s.livePlaylistLocked(t)
	}
	if s.total == 0 {
		s.log.Warn("using growing HLS playlist", "reason", "source duration unavailable")
	}
	if s.plan == nil {
		if s.total > 0 {
			return mediaPlaylistWithIndependence(s.span(), s.segDur, s.container, s.segName, independent, boundary)
		}
		done := make([]int, 0, len(s.done[0]))
		for n := range s.done[0] {
			done = append(done, n)
		}
		sort.Ints(done)
		return eventPlaylist(done, s.segDur, s.container, s.endSeg >= 0, s.segName, boundary)
	}
	if s.total > 0 {
		if t == 0 {
			if s.playlist == nil {
				s.playlist = planPlaylist(s.plan, s.vodTargetDurationLocked(), s.container, s.segName, boundary, false, true, 0, independent)
			}
			return s.playlist
		}
		return planPlaylist(s.plan, s.vodTargetDurationLocked(), s.container, s.segName, boundary, false, true, 0, independent)
	}
	// Unknown duration: list the contiguous completed prefix.
	return planPlaylist(s.plan, s.plan.TargetDuration(), s.container, s.segName, boundary, true, s.endSeg >= 0, s.listedLocked(t), independent)
}

func (s *Session) vodTargetDurationLocked() time.Duration {
	if s.vodTarget != 0 {
		return s.vodTarget
	}
	target := s.plan.TargetDuration()
	if s.adaptiveHLS && len(s.rungs) > 1 && s.container == ContainerFMP4 {
		// AVPlayer can cancel a request with no data after one target duration.
		// Allow time for a cold encoder even for init and byte-range requests,
		// where HTTP must wait for the published file before sending a body.
		target = max(target, 10*time.Second)
	}
	s.vodTarget = target
	return target
}

func (s *Session) playlistBoundaryLocked(t int) playlistBoundary {
	return func(b *bytes.Buffer, n int, first bool) {
		discont := n > 0 && s.discontBeforeLocked(t, n)
		if !first && !discont {
			return
		}
		init := ""
		if hasInitSegment(s.container) {
			init = initSegmentName(s.container)
			if s.fmp4ResetTracks[t] {
				scope, _ := s.clockLocked(n, t)
				saved := s.fmp4Inits[scope]
				if saved.seq > 0 && (scope.from > 0 || saved.reset) {
					init = fmt.Sprintf("init-%d.mp4", saved.seq)
				}
			}
			init = s.scopeMediaName(init)
		}
		writePlaylistBoundary(b, first, discont, init)
	}
}

// liveWindow is how many segments a live playlist lists. It slides: a live
// session runs for hours, and its consumer (Live TV's owned timeline) reads
// only the newest segments.
const liveWindow = 10

// livePlaylistLocked renders a live session's sliding playlist: the newest
// liveWindow segments of the contiguous completed prefix, each with the
// length ffmpeg actually cut (copy cuts at source keyframes, so lengths
// vary), and EXT-X-DISCONTINUITY-SEQUENCE counting the discontinuities that
// slid out (RFC 8216 section 4.3.3.3; Apple authoring rule 8.17).
func (s *Session) livePlaylistLocked(t int) []byte {
	listed := s.listedLocked(t)
	first := max(0, listed-liveWindow)
	discSeq := 0
	for n := 1; n < first; n++ {
		if s.discontBeforeLocked(t, n) {
			discSeq++
		}
	}
	// No playlist may commit a target before startup media establishes it.
	if s.liveTarget == 0 {
		return nil
	}
	target := s.liveTarget
	if s.retainsOwnedFMP4CopyCuts() {
		for n := first; n < listed; n++ {
			target = max(target, time.Duration(math.Ceil(s.liveDurationLocked(t, n).Seconds()))*time.Second)
		}
	}
	var b bytes.Buffer
	version := 3
	if hasInitSegment(s.container) {
		version = 7
	}
	b.WriteString("#EXTM3U\n")
	fmt.Fprintf(&b, "#EXT-X-VERSION:%d\n", version)
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", int(math.Ceil(target.Seconds())))
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", first)
	fmt.Fprintf(&b, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", discSeq)
	boundary := s.playlistBoundaryLocked(t)
	boundary(&b, first, true)
	for n := first; n < listed; n++ {
		if n > first {
			boundary(&b, n, false)
		}
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n%s\n", s.liveDurationLocked(t, n).Seconds(), s.segName(n))
	}
	if s.endSeg >= 0 {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.Bytes()
}

func (s *Session) liveDurationLocked(t, n int) time.Duration {
	if d := s.liveDurations[t][n]; d > 0 {
		return d
	}
	if s.plan != nil {
		return s.plan.Dur(n)
	}
	return s.segDur
}

// noteLiveDurationLocked records segment n's real length, keeping only what
// the sliding window can still list.
func (s *Session) noteLiveDurationLocked(t, n int, d time.Duration) {
	if d <= 0 {
		return
	}
	s.establishLiveTargetLocked(d)
	if s.liveDurations == nil {
		s.liveDurations = map[int]map[int]time.Duration{}
	}
	if s.liveDurations[t] == nil {
		s.liveDurations[t] = map[int]time.Duration{}
	}
	durations := s.liveDurations[t]
	durations[n] = d
	if len(durations) > 4*liveWindow {
		for k := range durations {
			if k < n-2*liveWindow {
				delete(durations, k)
			}
		}
	}
}

// listedLocked advances and returns how many segments track t's
// unknown-duration EVENT playlist lists: the contiguous completed prefix.
// It never shrinks, so pruning segments far behind the player (pruneLocked)
// cannot remove them from the playlist, which EVENT playlists forbid.
func (s *Session) listedLocked(t int) int {
	if t < 0 || t >= len(s.done) {
		t = 0
	}
	for len(s.listed) <= t {
		s.listed = append(s.listed, 0)
	}
	done := s.done[t]
	for done[s.listed[t]] {
		s.listed[t]++
	}
	return s.listed[t]
}

// rampTranscodesLocked reports whether the ramp replaces the first
// segments of a copy stream with a quick transcode (only then does the
// switch back to copy need a discontinuity). fMP4 copy sessions instead
// keep copying (with shorter segments): their init segment would change
// across the switch.
func (s *Session) rampTranscodesLocked() bool {
	return s.decision.VideoCopy && s.container == ContainerMPEGTS && s.info.Video() != nil
}

// discontBeforeLocked: a discontinuity is needed exactly where the encode
// parameters the decoder sees change — ramp encode -> copy, and in/out of
// governor-clamped segments. Same-codec/same-resolution preset changes
// (transcode ramp) need none, matching ordinary seek restarts. Planned
// TS discontinuities appear at the same media sequence on every rung so
// the discontinuity sequence still locates the same media after a switch.
func (s *Session) discontBeforeLocked(t, n int) bool {
	if s.inputDiscontinuities[n] || s.fmp4Inits[clockScope{t, n}].reset || s.rtxDiscontinuities[n] || s.liveDiscontinuities[n] || (t == 0 && s.copyDiscontinuities[n]) {
		return true
	}
	if s.plan == nil || n <= 0 || (t != 0 && s.container != ContainerMPEGTS) {
		return false
	}
	prev, cur := s.plan.ModeAt(n-1), s.plan.ModeAt(n)
	if prev == cur {
		return false
	}
	if prev == ModeFastStart && cur == ModeCopy {
		return s.rampTranscodesLocked()
	}
	return cur == ModeClamp || prev == ModeClamp
}

// runPlan is what one ffmpeg run starting at a segment must do.
type runPlan struct {
	decision  core.Decision
	hlsDur    time.Duration // -hls_time for this run
	fastStart bool
	mode      SegMode
	planEnd   int // exclusive; -1 = to the end (or unknown)
	rate      rateControl
	budgeted  bool
}

// runPlanLocked resolves the plan at seg into a run: decision (primary
// decision, fast-start or clamp variant, or the wanted rung's), segment
// length for ffmpeg's muxer and the segment where the mode changes.
func (s *Session) runPlanLocked(seg int) runPlan {
	return s.trackRatePlanLocked(s.wantTrack, s.decision, s.budgetCapKbps, s.budgetRung, seg).runPlan
}

func (s *Session) segmentRunPlanLocked(seg, requestedTrack, resolvedTrack int, decision core.Decision, capped bool) runPlan {
	rp := runPlan{decision: decision, hlsDur: s.segDur, planEnd: -1}
	if s.sourceLimitKbps > 0 && s.info.Video() != nil {
		rp.decision = sourceLimitedDecision(rp.decision, s.info, s.sourceLimitPicture)
		rp.mode = ModeTranscode
		return rp
	}
	if s.copyFallback {
		// Keep the published geometry, but never return to the failed copy
		// mode on a seek, a governor boundary, or a rendition switch.
		rp.mode = ModeTranscode
		return rp
	}
	if s.isDASH() || s.plan == nil {
		return rp
	}

	if requestedTrack != 0 {
		// The media playlist already commits every rendition to the base clock.
		// A lower rung must cut the same 2s startup slots before the 4s steady
		// slots, rather than labelling four seconds of media as a two-second slot.
		rp.mode = ModeTranscode
		if seg < s.plan.rampSegs {
			rp.hlsDur = s.plan.Dur(seg)
			rp.planEnd = s.plan.rampSegs
			rp.fastStart = true
		}
		return rp
	}
	rp.mode = s.plan.ModeAt(seg)
	rp.planEnd = s.plan.NextChange(seg)
	if rp.mode == ModeCopy && resolvedTrack != requestedTrack {
		rp.mode = ModeTranscode
	}
	switch rp.mode {
	case ModeFastStart:
		rp.fastStart = true
		rp.hlsDur = s.plan.Dur(seg)
		if s.rampTranscodesLocked() {
			if rp.decision.VideoCopy {
				rp.decision = fastStartDecision(rp.decision, s.info, s.adapt)
			} else {
				rp.decision.MaxHeight = minPositive(rp.decision.MaxHeight, s.adapt.FastStartMaxHeight)
			}
		}
	case ModeClamp:
		kbps := s.plan.ClampKbps(seg)
		if capped && rp.decision.EncodesVideo(s.info) {
			kbps = minPositive(kbps, rp.decision.BitrateKbps)
		}
		rp.decision = clampDecision(rp.decision, s.info, kbps)
	}
	// An in-session seek restart of a transcode (the playlist, and so the
	// segment lengths, are already fixed) still gets a fast start: the
	// first segments of the new run use the low-latency preset, then the
	// run chains into the steady preset. Copy sessions cannot do this
	// mid-playlist (the switch would need a discontinuity the player does
	// not have); they ramp when Plex restarts the session at the seek
	// offset, which is the usual seek path.
	//
	// An encoder without a fast-start setting (VA-API, QSV) would encode the
	// ramp with the steady arguments and then restart at its end: one more
	// device init, input open and seek a few seconds after every seek.
	if s.seekRampSeg == seg && s.adapt.FastStart && rp.mode == ModeTranscode && !rp.fastStart && s.fastStartChangesLocked(rp.decision) {
		rp.fastStart = true
		if end := seg + s.adapt.RampSegs; rp.planEnd < 0 || end < rp.planEnd {
			rp.planEnd = end
		}
	}
	return rp
}

// fastStartChangesLocked reports whether a run of decision d would encode
// with different arguments under FastStart, on this session's current
// accelerator (CPU after a hardware fallback).
func (s *Session) fastStartChangesLocked(d core.Decision) bool {
	if s.m == nil {
		return true
	}
	hw := s.hardware()
	accel := hw.hw
	if s.forceCPU {
		accel = core.HWAccel{Name: AccelNone}
	}
	encoder, _ := (runSpec{Info: s.info, Decision: d, Accel: accel, Features: s.featuresForLocked(hw)}).videoEncoder()
	return fastStartChangesEncoder(encoder)
}

// trackRatePlan is the steady encode for a requested track. capKbps is
// the total allowance after accounting for the encoder's minimum.
type trackRatePlan struct {
	track   int
	capKbps int
	runPlan
}

// steadyTrackPlan requests the rendition's steady decision without a segment variant.
const steadyTrackPlan = -1

func (s *Session) trackDecisionLocked(t int) core.Decision {
	return s.applyBudgetDecisionLocked(t, s.decision)
}

func (s *Session) applyBudgetDecisionLocked(t int, fallback core.Decision) core.Decision {
	return s.trackRatePlanLocked(t, fallback, s.budgetCapKbps, s.budgetRung, steadyTrackPlan).decision
}

func (s *Session) trackRatePlanLocked(t int, fallback core.Decision, capKbps, budgetRung, seg int) trackRatePlan {
	track := t
	if s.isDASH() {
		track, capKbps = rungForDashTrack(t), 0
	} else if capKbps > 0 && s.container == ContainerMPEGTS && budgetRung > t && budgetRung < len(s.rungs) {
		track = budgetRung
	}

	plan := trackRatePlan{track: track, capKbps: capKbps, runPlan: runPlan{decision: fallback}}
	var target, peak int
	if track >= 0 && track < len(s.rungs) {
		r := s.rungs[track]
		plan.decision, target, peak = r.decision, r.avgKbps, r.peakKbps
	}
	stepped := capKbps > 0 && track != t
	allowVBV := true
	if seg >= 0 {
		videoCopy := plan.decision.VideoCopy
		plan.runPlan = s.segmentRunPlanLocked(seg, t, track, plan.decision, capKbps > 0)
		allowVBV = plan.mode != ModeClamp && !(plan.mode == ModeFastStart && videoCopy && !plan.decision.VideoCopy)
	}
	if capKbps > 0 {
		d := &plan.decision
		limited := stepped
		if d.EncodesVideo(s.info) {
			plan.budgeted = true
			audio := decisionAudioKbps(s.info, *d)
			minimum := core.MinUploadBudgetKbps + audio
			plan.capKbps = max(capKbps, minimum)
			bitrate := max(minimum, minPositive(d.BitrateKbps, plan.capKbps))
			if d.BitrateKbps != bitrate {
				d.BitrateKbps = bitrate
				limited = true
			}
			target = videoBitrate(s.info, *d)
			if peak > 0 {
				peak = min(peak, peakKbps(plan.capKbps)) - audio
			}
		}
		if limited {
			d.Reason = core.UploadBudgetReason(plan.capKbps)
		}
	}
	if !allowVBV || !s.adapt.VBV || plan.decision.VideoCopy || peak <= 0 {
		return plan
	}
	if s.adaptiveHLS {
		// Keep the goodput limit and allow a configured shorter reservoir.
		// The adaptive rate planner also reserves audio and mux overhead.
		plan.rate.Quality = true
		if gp := s.goodput.Kbps(); gp > 0 {
			plan.rate.MaxrateKbps = max(gp*9/10, core.MinUploadBudgetKbps)
		}
		if s.adapt.VBVBufSeconds == 1 {
			plan.rate.BufsizeKbps = videoBitrate(s.info, plan.decision)
		}
		return plan
	}
	if gp := s.goodput.Kbps(); gp > 0 {
		// Leave a modest delivery margin while allowing the reservoir to
		// spend bits on complex scenes.
		if limit := gp * 9 / 10; limit > 0 {
			peak = min(peak, limit)
		}
	}
	peak = max(peak, core.MinUploadBudgetKbps)
	seconds := s.adapt.VBVBufSeconds
	if seconds <= 0 {
		seconds = 8
	}
	if capKbps > 0 {
		target = min(target, peak)
	}
	plan.rate = rateControl{Quality: true, MaxrateKbps: peak,
		BufsizeKbps: peak * seconds, TargetKbps: target}
	return plan
}

// maybeGovernLocked re-plans upcoming copy segments as clamped transcodes
// when their bitrate spikes over the measured goodput (the clamp plan lives
// in Timeline.Clamp, segment_plan.go).
func (s *Session) maybeGovernLocked() {
	if !s.governorOn || s.plan == nil || s.goodput.Samples() < 2 || len(s.segSizes) == 0 {
		return
	}
	if s.videoTranscodingOff() {
		return
	}
	goodput := s.goodput.Kbps()
	if goodput <= 0 {
		return
	}
	// Only alter not-yet-requested segments in the encoder read-ahead
	// window. Only MPEG-TS copy sessions enable the governor, so clamped
	// segments can splice cleanly without changing an EXT-X-MAP init header.
	limit := s.aheadLimit()
	if limit <= 0 {
		limit = int(24 * time.Second / s.segDur)
	}
	maxSegs := limit
	if maxSegs < 2 {
		maxSegs = 2
	}
	margin := s.adapt.SpikeMargin
	if margin < 1 {
		margin = 1.25
	}
	clamp := max(300, goodput*8/10)
	if decisionAudioKbps(s.info, s.decision)+minRungVideoKbps > clamp {
		return
	}
	for n := s.lastReq + 1; n <= s.lastReq+maxSegs; n++ {
		if s.plan.ModeAt(n) != ModeCopy || s.plan.ClampKbps(n) != 0 {
			continue
		}
		sz := s.segSizes[n]
		if sz <= 0 {
			continue
		}
		dur := s.plan.Dur(n)
		if dur <= 0 {
			dur = s.segDur
		}
		kbps := int(float64(sz*8) / dur.Seconds() / 1000)
		if float64(kbps) <= float64(goodput)*margin {
			continue
		}
		// Clamp total output below observed goodput; clampDecision retains
		// the source resolution and audio selection.
		s.plan.SetClamp(n, clamp)
		s.playlist = nil
		// Stop the active primary copy run at the new boundary. The run's
		// normal chaining path starts a clamp encode there; discard any copy
		// files already written at or beyond it so they cannot win a request
		// race before the replacement is complete.
		if r := s.cur; r != nil && r.track == 0 && r.mode == ModeCopy &&
			(r.planEnd < 0 || n < r.planEnd) {
			r.planEnd = n
			for produced := range s.done[0] {
				if produced >= n {
					delete(s.done[0], produced)
					_ = os.Remove(s.trackSegPath(0, produced))
				}
			}
		}
		s.log.Info("governed VBR spike", "segment", n, "sourceKbps", kbps,
			"goodputKbps", goodput, "clampKbps", clamp)
		break // one clamp run at a time; re-evaluate after it completes
	}
}

// Startup uses the existing muxer's first completed segment as a bounded
// observation, not a prediction of future GOPs. One nominal interval of
// headroom tolerates ordinary copy-cut variation without changing cuts.
func (s *Session) establishLiveTargetLocked(d time.Duration) {
	if s.liveTarget == 0 && d > 0 {
		base := s.segDur
		if base <= 0 {
			base = DefaultSegmentDuration
		}
		if s.ownedRelay && s.decision.VideoCopy && s.info.Container == "mpegts" {
			// This is the private producer playlist. The owned timeline sets
			// the public target and can split or re-encode an oversized cut.
			base = max(base, 6*time.Second)
		}
		s.liveTarget = time.Duration(math.Ceil(max(2*base, d).Seconds())) * time.Second
	}
}

func (s *Session) awaitLiveTarget(ctx context.Context, track int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.measuredArchive && !s.measuredMKV && (!s.liveInput || s.total != 0 || s.isDASH()) {
		return nil
	}
	timeout := s.m.opts.stallTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for s.liveTarget == 0 || (s.measuredArchive && len(s.archiveEnds) == 0) || s.measuredMatroskaAwaitOpeningLocked() {
		if s.inputRecoveryPending {
			waitCtx, cancel := context.WithTimeout(ctx, s.mediaPublicationWaitLocked())
			err := s.waitHLSHeaderRecoveryLocked(waitCtx)
			cancel()
			if err != nil {
				return err
			}
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.closed {
			return fmt.Errorf("transcode: session closed")
		}
		if s.failErr != nil && (!s.measuredArchive || s.inputFailed || s.sessionExhausted || errors.Is(s.failErr, errHardwareDevice)) {
			return s.failErr
		}
		// Live lazy/ladder sessions cannot wait for a segment GET: there is no
		// media URL to request until this first playlist can be published.
		if s.cur == nil && !s.pendingStart {
			s.wantTrack = track
			if err := s.startRunForLocked(0, false, "live playlist startup"); err != nil {
				return err
			}
		}
		ch := s.changed
		s.mu.Unlock()
		var err error
		select {
		case <-ch:
		case <-ctx.Done():
			err = ctx.Err()
		case <-timer.C:
			err = fmt.Errorf("transcode: live playlist startup timed out")
		}
		s.mu.Lock()
		if err != nil {
			return err
		}
	}

	return ctx.Err()
}

type liveTargetError struct {
	segment          int
	duration, target time.Duration
}

func (e *liveTargetError) Error() string {
	return fmt.Sprintf("transcode: live segment %d duration %s exceeds fixed target %s", e.segment, e.duration, e.target)
}

func (s *Session) validateLiveDurationLocked(n int, d time.Duration) error {
	s.establishLiveTargetLocked(d)
	if d > 0 && s.retainsOwnedFMP4CopyCuts() {
		// The owned timeline enforces its own fixed target. It needs the
		// original fragment to re-encode a cut that no longer fits.
		return nil
	}
	// EXTINF is printed to six decimal places; compare that same value using
	// RFC 8216 nearest-integer rounding, including the half-second boundary.
	if d <= 0 || math.Round(math.Round(d.Seconds()*1e6)/1e6) > s.liveTarget.Seconds() {
		return &liveTargetError{n, d, s.liveTarget}
	}
	return nil
}

func (s *Session) retainsOwnedFMP4CopyCuts() bool {
	return s.ownedRelay && s.container == ContainerFMP4 && s.decision.VideoCopy
}
