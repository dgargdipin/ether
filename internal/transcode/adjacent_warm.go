package transcode

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	adjacentWarmWindow   = 7 * time.Second
	clientRungWarmWindow = 10 * time.Second
	adjacentWarmCooldown = 25 * time.Second
	warmReplaceCooldown  = 2 * time.Second
	adjacentTimelineAge  = 20 * time.Second
	adaptiveFetchGrace   = 3 * time.Second
)

type rungWarmOrigin uint8

const (
	automaticRungWarm rungWarmOrigin = iota
	clientRungWarm
	mediaRungWarm
)

type adjacentRungWarm struct {
	from, track, segment int
	origin               rungWarmOrigin
	planning             bool
	serving              bool
	starting             <-chan struct{}
	launchDone           chan struct{}
	launchErr            error
	done                 chan struct{}
	through              int
	ctx                  context.Context
	cancel               context.CancelFunc
	run                  *run
	drained              <-chan struct{}
	segmentsPerSecond    float64
}

// ObservePlaybackPosition supplies the actual player clock. Segment GETs alone
// can be download probes or buffer fill and cannot establish buffered lead.
func (s *Session) ObservePlaybackPosition(position time.Duration, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if state != "playing" && state != "buffering" {
		s.playbackReportedAt = time.Time{}
		s.cancelAdjacentWarmLocked()
		return
	}
	now := s.m.now()
	s.playbackReportedAt = now
	s.playbackPosition = position
	s.playbackBuffering = state == "buffering"
	s.maybeWarmAdjacentLocked()
}

func (s *Session) maybeWarmAdjacentLocked() {
	if s.fixedVelaQuality() || s.velaOpening != nil || s.recoveryLadder || len(s.rungs) > 0 && s.rungs[0].decision.VideoCopy {
		return
	}
	now, detail := s.adjacentWarmTimeLocked(false, nil)
	r := s.cur
	if detail != "" || r.finished || !r.spec.Decision.EncodesVideo(s.info) ||
		s.deliveredTrack != r.track || s.deliveredCount < 2 || s.deliveredSeg < s.lastReq-1 ||
		s.playbackReportedAt.IsZero() {
		return
	}
	reportAge := now.Sub(s.playbackReportedAt)
	if reportAge < 0 || reportAge > adjacentTimelineAge {
		return
	}
	position := s.playbackPosition + reportAge
	buffering := s.playbackBuffering
	lead := s.segStart(s.deliveredSeg+1) - position
	up := lead >= 2*s.segDur && !buffering
	if !up && lead > s.segDur && !buffering {
		return
	}

	track := s.adjacentTrackLocked(r.track, up)
	if track < 0 {
		return
	}
	start := s.deliveredSeg
	if up {
		start++
	}
	s.queueRungWarmLocked(track, start, now, automaticRungWarm)
}

// WarmRung starts a single rendition on the same spare slot as automatic
// warming. A segment GET retains ownership of any foreground switch. On
// success, detail is "replaced" if this hint superseded a speculative warm.
func (s *Session) WarmRung(ctx context.Context, id string) (reason, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Recheck admission after releasing the lock to drain a superseded warm.
	// A foreground request can change the run, its track, or the segment clock.
	for replaced := false; ; replaced = true {
		if !s.velaRungSwitch || s.closed {
			return "adaptive_unavailable", ""
		}
		track := s.rungTrack(id)
		var replace *adjacentRungWarm
		if warm := s.adjacentWarm; !replaced && track >= 0 && warm != nil && warm.track != track &&
			warm.origin != mediaRungWarm && !warm.serving && warm.run != s.cur {
			replace = warm
		}
		now, detail := s.adjacentWarmTimeLocked(true, replace)
		if detail != "" {
			return "warm_unavailable", detail
		}
		if s.wantTrack != s.cur.track {
			return "warm_unavailable", "rung_switch_pending"
		}
		if track < 0 || !s.rungWithinAdaptiveCapLocked(track) ||
			!s.adaptiveRungAdmittedLocked(track) || !s.ladderSpeedAdmittedLocked(track) {
			return "variant_unavailable", ""
		}
		if track == s.cur.track || !s.rungs[track].decision.EncodesVideo(s.info) {
			return "warm_not_needed", ""
		}
		if s.videoTranscodingOff() {
			return "warm_unavailable", "transcoding_off"
		}

		// Explicit hints use the media request clock without waiting for a
		// playback report or the automatic cooldown.
		start := max(s.cur.startSeg, s.lastReq)
		if !s.rungWarmNeededLocked(track, start, clientRungWarm) {
			return "warm_not_needed", ""
		}
		if replace == nil {
			if reason, detail := s.queueRungWarmLocked(track, start, now, clientRungWarm); reason != "" {
				return reason, detail
			}
			reason, detail := s.waitClientRungWarmLocked(ctx, s.adjacentWarm)
			if reason == "" && replaced {
				detail = "replaced"
			}
			return reason, detail
		}

		if !s.lastWarmReplacement.IsZero() && now.Sub(s.lastWarmReplacement) < warmReplaceCooldown {
			return "warm_unavailable", "cooldown"
		}
		if ctx.Err() != nil {
			return "warm_unavailable", ""
		}
		s.lastWarmReplacement = now
		s.warmReplacementDraining = true
		s.cancelAdjacentWarmLocked()
		drained := s.waitRungWarmDrainLocked(ctx, replace.done)
		s.warmReplacementDraining = false
		if !drained {
			return "warm_unavailable", "drain_not_ready"
		}
	}
}

func (s *Session) waitClientRungWarmLocked(ctx context.Context, warm *adjacentRungWarm) (string, string) {
	s.mu.Unlock()
	select {
	case <-warm.launchDone:
	case <-warm.ctx.Done():
	case <-ctx.Done():
	}
	s.mu.Lock()
	if warm.run != nil && (s.cur == warm.run || s.adjacentWarm == warm && warm.ctx.Err() == nil) {
		return "", ""
	}
	if errors.Is(warm.launchErr, errHardwareCapacity) || errors.Is(warm.launchErr, ErrVAAPIToneCapacity) {
		return "warm_unavailable", "encoder_busy"
	}
	return "warm_unavailable", ""
}

func (s *Session) waitRungWarmDrainLocked(ctx context.Context, done <-chan struct{}) bool {
	ctx, cancel := context.WithTimeout(ctx, adjacentWarmWindow)
	defer cancel()
	s.mu.Unlock()
	defer s.mu.Lock()
	select {
	case <-done:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func (s *Session) adjacentWarmTimeLocked(demand bool, replacing *adjacentRungWarm) (time.Time, string) {
	r := s.cur
	switch {
	case !s.velaRungSwitch && !(demand && s.fixedVelaQuality()) || s.m == nil || s.closed:
		return time.Time{}, "adaptive_inactive"
	case s.liveInput:
		return time.Time{}, "live_input"
	case s.archiveInput:
		return time.Time{}, "archive_input"
	case s.speculative:
		return time.Time{}, "speculative"
	case s.qualityPinned && !(demand && s.fixedVelaQuality()):
		return time.Time{}, "quality_pinned"
	case s.shortMedia:
		return time.Time{}, "short_media"
	case s.sourceLimitKbps > 0:
		return time.Time{}, "source_limited"
	case s.plan == nil || s.total <= 0:
		return time.Time{}, "plan_not_ready"
	case !s.isDASH() && s.container != ContainerFMP4 && s.container != ContainerMPEGTS:
		return time.Time{}, "unsupported_container"
	case s.pausedAt.Load() != 0:
		return time.Time{}, "paused"
	case s.stoppedAt.Load() != 0 || r != nil && r.stopped:
		return time.Time{}, "stopped"
	case s.inputFailed:
		return time.Time{}, "input_failed"
	case s.failedInputDrain != nil || s.headerRecovering || s.retryRecovering:
		return time.Time{}, "recovering"
	case s.skipProbing:
		return time.Time{}, "skip_probing"
	case s.pendingStart:
		return time.Time{}, "rung_switch_pending"
	case s.starting != nil && (replacing == nil || s.starting != replacing.starting):
		return time.Time{}, "starting"
	case r == nil:
		return time.Time{}, "no_current_run"
	case r.rtx:
		return time.Time{}, "rtx_active"
	case s.warmReplacementDraining || !s.adjacentDrainReadyLocked():
		return time.Time{}, "drain_not_ready"
	case s.handoff != nil:
		return time.Time{}, "handoff"
	case s.adjacentWarm != nil && s.adjacentWarm != replacing:
		return time.Time{}, "warm_in_flight"
	}
	now := s.m.now()
	if !demand && now.Sub(s.lastAdjacentWarm) < adjacentWarmCooldown {
		return time.Time{}, "cooldown"
	}
	if s.m.opts.cpuLoad != nil && s.m.opts.cpuLoad() >= vaapiHighCPU {
		return time.Time{}, "cpu_high"
	}
	return now, ""
}

// A fixed presentation prepares another rung on the spare encoder slot.
func (s *Session) prepareFixedFallbackLocked(ctx context.Context, track, segment int) error {
	if s.closed {
		return core.ErrNotAvailable
	}
	if s.segmentPublishedLocked(track, segment) {
		return nil
	}
	warm := s.adjacentWarm
	if warm != nil && (warm.track != track || warm.segment != segment) {
		if warm.serving || warm.run != nil && warm.run == s.cur {
			return core.ErrNotAvailable
		}
		if _, detail := s.adjacentWarmTimeLocked(true, warm); detail != "" || !s.rungWithinAdaptiveCapLocked(track) {
			return core.ErrNotAvailable
		}
		s.warmReplacementDraining = true
		s.cancelAdjacentWarmLocked()
		drained := s.waitRungWarmDrainLocked(ctx, warm.done)
		s.warmReplacementDraining = false
		if err := ctx.Err(); err != nil {
			return err
		}
		if !drained {
			return core.ErrNotAvailable
		}
		warm = s.adjacentWarm
	}
	if warm == nil {
		now, detail := s.adjacentWarmTimeLocked(true, nil)
		if detail != "" || !s.rungWithinAdaptiveCapLocked(track) {
			return core.ErrNotAvailable
		}
		if reason, _ := s.queueRungWarmLocked(track, segment, now, mediaRungWarm); reason != "" {
			return core.ErrNotAvailable
		}
		warm = s.adjacentWarm
	}
	if warm.track != track || warm.segment != segment {
		return core.ErrNotAvailable
	}
	for s.adjacentWarm == warm && !s.closed {
		if s.segmentPublishedLocked(track, segment) {
			return nil
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-warm.ctx.Done():
		case <-ctx.Done():
		}
		s.mu.Lock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if warm.ctx.Err() != nil {
			break
		}
	}
	return core.ErrNotAvailable
}

func (s *Session) rungWarmNeededLocked(track, start int, origin rungWarmOrigin) bool {
	return start < s.total && (origin == mediaRungWarm || start < s.total-1 &&
		!(s.segmentPublishedLocked(track, start) && s.segmentPublishedLocked(track, start+1)))
}

func (s *Session) queueRungWarmLocked(track, start int, now time.Time, origin rungWarmOrigin) (reason, detail string) {
	if !s.rungWarmNeededLocked(track, start, origin) {
		return "warm_not_needed", ""
	}
	window := adjacentWarmWindow
	if origin == clientRungWarm {
		// A client may spend several seconds gathering startup samples before
		// its first request for the warmed rendition.
		window = clientRungWarmWindow
	}
	ctx, cancel := context.WithTimeout(context.Background(), window)
	slotCtx, release, err := s.m.acquirePrioritySlot(ctx, slotAdjacentRung, false)
	if err != nil {
		cancel()
		return "warm_unavailable", "no_slot"
	}
	work, err := s.encoder.reserve(1)
	if err != nil {
		cancel()
		release()
		return "warm_unavailable", "encoder_busy"
	}
	warm := &adjacentRungWarm{
		from: s.cur.track, track: track, segment: start, through: start + 1,
		origin: origin, ctx: slotCtx, cancel: cancel, done: make(chan struct{}), launchDone: make(chan struct{}),
	}
	s.adjacentWarm = warm
	if origin != mediaRungWarm {
		s.lastAdjacentWarm = now
	}
	go func() {
		defer close(warm.done)
		defer work[0].finish()
		s.startAdjacentWarm(slotCtx, warm, release)
	}()
	return "", ""
}

func (s *Session) adjacentTrackLocked(active int, up bool) int {
	idx := active
	if s.isDASH() {
		idx = rungForDashTrack(active)
	}
	if idx < 0 || idx >= len(s.rungs) {
		return -1
	}
	var candidates []core.HLSRung
	if s.adaptiveHLS {
		candidates, _ = s.adaptiveRungsLocked()
	} else {
		rungs := s.rungsLocked()
		base := rungs[idx]
		for i, rung := range rungs {
			if rung.Codec == base.Codec && rung.DynamicRange == base.DynamicRange && !s.failedRungs[s.videoTrackForRung(i)] &&
				s.adaptiveRungAdmittedLocked(i) && s.ladderSpeedAdmittedLocked(i) {
				candidates = append(candidates, rung)
			}
		}
		candidates = core.OneEncodePerResolution(candidates)
	}
	width, height := s.rungs[idx].width, s.rungs[idx].height
	if idx == 0 && s.adaptiveHLS {
		width, height = s.adaptiveBaseSizeLocked()
	}
	current := width * height
	best, bestDelta := -1, 0
	for _, candidate := range candidates {
		next := s.rungTrack(candidate.ID)
		if next < 0 || candidate.VideoCopy {
			continue
		}
		delta := candidate.Width*candidate.Height - current
		if !up {
			delta = -delta
		}
		if delta > 0 && (best < 0 || delta < bestDelta) {
			best, bestDelta = next, delta
		}
	}
	return best
}

func (s *Session) startAdjacentWarm(ctx context.Context, warm *adjacentRungWarm, release func()) {
	defer release()
	s.mu.Lock()
	if s.adjacentWarm != warm || ctx.Err() != nil || s.closed || s.cur == nil || s.cur.track != warm.from ||
		s.wantTrack != warm.from || s.pendingStart || s.starting != nil || !s.adjacentDrainReadyLocked() ||
		s.handoff != nil || s.failedInputDrain != nil || s.headerRecovering || s.retryRecovering || s.skipProbing {
		if s.adjacentWarm == warm {
			s.cancelAdjacentWarmLocked()
		}
		close(warm.launchDone)
		s.mu.Unlock()
		return
	}
	warm.planning = true
	s.wantTrack = warm.track
	err := s.startRunAttemptLocked(ctx, warm.segment, false, false, false, false, nil, nil, warm)
	warm.launchErr = err
	close(warm.launchDone)
	if warm.planning {
		s.wantTrack = warm.from
	}
	if err != nil || warm.run == nil {
		s.log.Debug("adjacent encoder unavailable", "track", warm.track, "segment", warm.segment, "err", err)
		if s.adjacentWarm == warm {
			s.cancelAdjacentWarmLocked()
		}
		if warm.drained == nil {
			warm.drained = s.reaping
		}
		warm.cancel()
	}
	s.broadcastLocked()
	s.mu.Unlock()

	select {
	case <-ctx.Done():
	case <-s.encoder.cancel:
	}
	s.mu.Lock()
	if s.adjacentWarm == warm {
		s.cancelAdjacentWarmLocked()
	}
	drained := warm.drained
	s.mu.Unlock()
	if drained != nil {
		<-drained
	}
}

func (s *Session) adaptiveForegroundTrackLocked() int {
	if s.pendingStart {
		return s.pendingTrack
	}
	if s.cur != nil && !s.cur.finished && !s.cur.stopped {
		return s.cur.track
	}
	return -1
}

// An adaptive probe can produce its own media while the foreground rung
// still has demand. With no spare capacity, give recent foreground GETs a
// short grace period before allowing the serial switch.
func (s *Session) adaptiveRungDemandLocked(track, segment int, init bool, attempted *bool) (bool, time.Duration) {
	if !s.velaRungSwitch || !s.adaptiveHLS {
		return false, 0
	}
	foreground := s.adaptiveForegroundTrackLocked()
	if foreground == track {
		return false, 0
	}
	warm := s.adjacentWarm
	if s.velaOpening != nil {
		// An actual GET owns this switch. Reuse a launched matching run
		// immediately. A pending speculative launch must yield to demand.
		if warm != nil && warm.track == track && warm.run != nil &&
			(init || segment >= warm.run.startSeg) && !warm.run.finished && !warm.run.stopped && warm.ctx.Err() == nil &&
			!s.pendingStart && s.handoff == nil && s.resumeAdjacentRungLocked(warm) {
			s.promoteAdjacentRungLocked(warm, max(segment, warm.run.startSeg))
		} else if warm != nil && !warm.serving {
			s.cancelAdjacentWarmLocked()
		}
		return false, 0
	}
	grace := s.adaptiveFetchGraceLocked(foreground)
	if warm != nil && warm.track == track && warm.ctx.Err() == nil {
		next := warm.segment
		if warm.run != nil {
			next = warm.run.next()
		}
		ahead := !init && segment >= next
		if ahead {
			// Only wait for output the warm can reach within the restart budget.
			limit := float64(s.restartLimit()) + warm.segmentsPerSecond*max(0, s.m.opts.restartAhead.Seconds())
			if float64(segment-next) > limit {
				s.cancelAdjacentWarmLocked()
				*attempted = true
				return false, 0
			}
		}
		if init || ahead {
			if !init {
				warm.serving = true
			}
			*attempted = true
			if warm.run == nil {
				return true, 0
			}
			if !warm.run.finished && !warm.run.stopped {
				if s.resumeAdjacentRungLocked(warm) {
					warm.through = max(warm.through, segment+1)
					if ahead && warm.origin != mediaRungWarm {
						// A segment GET on a hinted rung can take over while
						// the encoder is still catching up to it.
						if !s.pendingStart && s.handoff == nil {
							s.promoteAdjacentRungLocked(warm, segment)
						}
					}
					return true, 0
				}
			}
			s.cancelAdjacentWarmLocked()
		}
	}
	if foreground < 0 {
		return false, 0
	}
	d := s.trackDecisionLocked(track)
	if !*attempted && !s.videoTranscodingOff() && d.EncodesVideo(s.info) {
		if now, detail := s.adjacentWarmTimeLocked(true, nil); detail == "" {
			*attempted = true
			if reason, _ := s.queueRungWarmLocked(track, segment, now, mediaRungWarm); reason == "" {
				return true, 0
			}
		}
	}
	return false, grace
}

func (s *Session) adaptiveFetchGraceLocked(track int) time.Duration {
	if at := s.adaptiveMediaFetched[track]; !at.IsZero() {
		return max(0, adaptiveFetchGrace-s.m.now().Sub(at))
	}
	return 0
}

// The adaptive producer becomes foreground only when a media GET can
// actually use its published output and the old rung has no recent GET.
func (s *Session) adoptAdaptiveRungLocked(track, segment int) bool {
	warm := s.adjacentWarm
	if !s.adaptiveHLS || warm == nil || warm.track != track || warm.ctx.Err() != nil ||
		warm.run == nil || warm.run.finished || warm.run.stopped || warm.run.produced == 0 ||
		segment < warm.run.startSeg || segment > warm.run.maxDone {
		return false
	}
	warm.serving = true
	if s.pendingStart || s.velaOpening == nil && s.adaptiveFetchGraceLocked(s.adaptiveForegroundTrackLocked()) > 0 || !s.resumeAdjacentRungLocked(warm) {
		return false
	}
	s.promoteAdjacentRungLocked(warm, segment)
	return true
}

// A matching GET can wait for an overlapping launch, then take ownership of
// its encoder and all already published output on the shared segment clock.
func (s *Session) claimAdjacentWarmLocked(track, segment int) (pending bool) {
	warm := s.adjacentWarm
	if warm == nil || warm.track != track || segment < warm.segment || s.handoff != nil {
		return false
	}
	if warm.ctx.Err() != nil {
		s.cancelAdjacentWarmLocked()
		return false
	}
	if warm.run == nil {
		warm.serving = true
		return true
	}
	if warm.run.finished || warm.run.stopped || s.pendingStart ||
		segment < warm.run.next() && !s.segmentPublishedLocked(track, segment) {
		s.cancelAdjacentWarmLocked()
		return false
	}
	if !s.resumeAdjacentRungLocked(warm) {
		s.cancelAdjacentWarmLocked()
		return false
	}
	s.promoteAdjacentRungLocked(warm, segment)
	return false
}

func (s *Session) resumeAdjacentRungLocked(warm *adjacentRungWarm) bool {
	if warm.run.paused && warm.run.proc.Resume() != nil {
		return false
	}
	warm.run.paused = false
	return true
}

func (s *Session) promoteAdjacentRungLocked(warm *adjacentRungWarm, segment int) {
	s.adjacentWarm = nil
	s.stopCurrentRunLocked()
	warm.drained = s.reaping
	s.cur, s.wantTrack, s.resumeAt = warm.run, warm.track, -1
	s.cur.warmCatchupSegment = segment
	s.runSeq = warm.run.seq
	s.deliveredCount = 0
	s.endSeg = -1
	if s.adaptiveHLS {
		s.adaptiveLastRequest = s.m.now()
	}
	s.log.Debug("using warmed rendition", "track", warm.track, "segment", segment)
	warm.cancel()
	s.broadcastLocked()
}

func (s *Session) cancelAdjacentWarmLocked() {
	warm := s.adjacentWarm
	if warm == nil {
		return
	}
	s.adjacentWarm = nil
	warm.cancel()
	if warm.run != nil {
		active := s.cur
		s.cur = warm.run
		s.stopCurrentRunLocked()
		s.cur = active
		warm.drained = s.reaping
	}
	s.broadcastLocked()
}

func (s *Session) adjacentDrainReadyLocked() bool {
	if s.reaping != nil {
		select {
		case <-s.reaping:
			s.reaping = nil
		default:
			return false
		}
	}
	return true
}
