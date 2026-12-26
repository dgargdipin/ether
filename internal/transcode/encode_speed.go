package transcode

import (
	"math"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

const (
	speedSampleWindow     = 2 * time.Second
	speedSampleTTL        = 3 * time.Minute
	slowEncodeSpeed       = 0.95
	ladderAdmissionSpeed  = 1.3
	ladderWithdrawalSpeed = 1.1
	unknownLadderSpeed    = -1
)

type ladderSpeedSample struct {
	admission float64
	estimate  float64
}

// A sample belongs to a specific encoding workload and the load observed while
// producing it. An idle device or an SDR encode cannot qualify a busy HDR run.
type encodeSpeedKey struct {
	device, encoder, inputCodec, inputFormat      string
	inputWidth, inputHeight, width, height        int
	fps, outputFPS, inputDepth, cpuLoad, otherGPU int
	inputRange, toneRoute                         string
	tenBit, toneMap, burn, hardwareDecode         bool
}

type encodeSpeedSampler struct {
	key        encodeSpeedKey
	baseline   Progress
	slow       int
	ladderSlow int
	checkedAt  time.Time
}

func (m *Manager) encodeSpeedKey(spec runSpec, cmd Command, held *hardwareReservation) encodeSpeedKey {
	video := spec.Info.Video()
	if video == nil {
		return encodeSpeedKey{}
	}
	encoder, _ := spec.videoEncoder()
	pic := spec.hardwareLoad()
	device, _, _ := hardwareCommand(cmd)
	key := encodeSpeedKey{
		device: device, encoder: encoder, inputCodec: video.Codec, inputFormat: video.PixelFormat,
		inputWidth: video.Width, inputHeight: video.Height, width: pic.width, height: pic.height,
		fps: int(math.Round(video.FrameRate * 10)), tenBit: pic.tenBit,
		outputFPS: int(math.Round(spec.Decision.H264FrameRate * 10)), inputDepth: video.BitDepth,
		inputRange: encodedRange(video), toneRoute: encodeToneRoute(spec, cmd.Args),
		toneMap: spec.Decision.ToneMap, burn: spec.Decision.BurnSubtitles, hardwareDecode: hasHardwareDecode(cmd.Args),
	}
	if runner, ok := m.runner.(hardwareRunner); ok && device != "" {
		cmd.hardwareReservation = held
		key.otherGPU = runner.gate.otherLoad(device, cmd)
	}
	if m.opts.cpuLoad != nil {
		// Round CPU load into bands so normal jitter does not invalidate samples.
		key.cpuLoad = int(m.opts.cpuLoad() / 25)
	}
	return key
}

func encodeToneRoute(spec runSpec, args []string) string {
	if !spec.Decision.ToneMap {
		return ""
	}
	graph := filterGraph(args)
	if hardwareToneGraph(videoPlan{graph: graph, inputArgs: args}) {
		if choice := spec.vaapiToneDecision; choice != nil && choice.method != "" {
			return string(choice.method)
		}
		return "gpu"
	}
	switch {
	case strings.Contains(graph, "scale_vaapi="):
		return "cpu-with-vaapi-scale"
	case strings.Contains(graph, "tonemapx="):
		return "tonemapx"
	default:
		return "cpu"
	}
}

func (m *Manager) measuredEncodeSpeed(spec runSpec, cmd Command) float64 {
	key := m.encodeSpeedKey(spec, cmd, cmd.hardwareReservation)
	m.encodeSpeedsMu.Lock()
	defer m.encodeSpeedsMu.Unlock()
	if m.encodeSpeeds == nil {
		return 0
	}
	sample, ok := m.encodeSpeeds.Get(key)
	if !ok || time.Since(sample.at) > speedSampleTTL {
		return 0
	}
	return sample.speed
}

type encodeSpeedSample struct {
	at    time.Time
	speed float64
}

// Use successive FFmpeg progress reports to measure media produced per second.
// The cumulative speed includes startup and any time spent paused for the player.
func (s *Session) observeEncodeSpeedLocked(r *run) {
	sample := &r.speedSampler
	if r.speedCommand.Args == nil || r.paused || r.stopped || r.finished || s.cur != r {
		*sample = encodeSpeedSampler{}
		return
	}
	if r.inputWait != nil && r.inputWait.EncoderInputWaitingForData() {
		// A boolean observation cannot establish how much of the window was
		// spent waiting. Drop it even if FFmpeg has sent no new progress.
		r.speedInputWaiting = true
		*sample = encodeSpeedSampler{}
		return
	}
	now := s.m.now()
	if r.speedInputWaiting {
		// Reports made before we observed recovery can still include source
		// wait. Start a new window from the first report after this point.
		r.speedInputReadyAt = now
		r.speedInputWaiting = false
	}
	r.progressMu.Lock()
	p := r.progress
	r.progressMu.Unlock()
	if p.Ended || p.Updated.Sub(r.started) < speedSampleWindow || now.Sub(p.Updated) > 2*speedSampleWindow {
		*sample = encodeSpeedSampler{}
		return
	}
	if p.Frame <= 0 || !p.Updated.After(sample.checkedAt) || !p.Updated.After(r.speedInputReadyAt) {
		return
	}
	key := s.m.encodeSpeedKey(r.spec, r.speedCommand, r.speedReservation)
	if sample.key != key {
		*sample = encodeSpeedSampler{key: key, baseline: p, checkedAt: p.Updated}
		return
	}
	sample.checkedAt = p.Updated
	elapsed := p.Updated.Sub(sample.baseline.Updated)
	if elapsed < speedSampleWindow {
		return
	}
	speed := float64(p.OutTime-sample.baseline.OutTime) / float64(elapsed)
	if key.fps > 0 && !r.spec.Info.Video().VariableFrameRate {
		fps := float64(key.fps) / 10
		if cap := r.spec.Decision.H264FrameRate; cap > 0 {
			fps = min(fps, cap)
		}
		speed = min(speed, float64(p.Frame-sample.baseline.Frame)/elapsed.Seconds()/fps)
	}
	sample.baseline = p
	if speed < 0 || math.IsNaN(speed) || math.IsInf(speed, 0) || elapsed > 3*speedSampleWindow {
		sample.slow = 0
		sample.ladderSlow = 0
		return
	}

	if speed < ladderWithdrawalSpeed {
		sample.ladderSlow++
	} else {
		sample.ladderSlow = 0
	}
	prior, sampled := s.ladderSpeeds[r.track]
	previous := prior.admission
	if !sampled {
		rung := r.track
		if s.isDASH() {
			rung = rungForDashTrack(r.track)
		}
		if rung >= 0 && rung < len(s.rungs) {
			admission, estimate := s.ladderRungSpeedLocked(rung)
			if admission >= ladderAdmissionSpeed {
				previous, prior.estimate = ladderAdmissionSpeed, estimate
			}
		}
	}
	if speed >= ladderAdmissionSpeed || sample.ladderSlow >= 2 || previous >= ladderWithdrawalSpeed {
		if s.ladderSpeeds == nil {
			s.ladderSpeeds = make(map[int]ladderSpeedSample)
		}
		if speed >= ladderWithdrawalSpeed || sample.ladderSlow >= 2 {
			s.ladderSpeeds[r.track] = ladderSpeedSample{admission: speed, estimate: speed}
		} else if !sampled {
			// Keep admission until a second slow sample confirms withdrawal.
			// The policy floor has no corresponding speed measurement.
			s.ladderSpeeds[r.track] = ladderSpeedSample{admission: previous, estimate: prior.estimate}
		}
		if s.dash != nil && (previous >= ladderWithdrawalSpeed) != (s.ladderSpeeds[r.track].admission >= ladderWithdrawalSpeed) {
			s.dash.mpd = nil
		}
	}
	m := s.m
	m.encodeSpeedsMu.Lock()
	if m.encodeSpeeds == nil {
		m.encodeSpeeds = lru.New(lru.Options[encodeSpeedKey, encodeSpeedSample]{MaxEntries: 512})
	}
	if speed < slowEncodeSpeed {
		sample.slow++
	} else {
		sample.slow = 0
	}
	if speed >= 1 || sample.slow >= 2 {
		m.encodeSpeeds.Add(key, encodeSpeedSample{at: p.Updated, speed: speed})
	}
	m.encodeSpeedsMu.Unlock()

	next, height := r.next(), nextEncodeHeight(key.height)
	if sample.slow < 2 || !s.autoEncodeQuality || s.speculative || s.encodeQualityPinnedLocked(r.track) ||
		height == 0 || next > s.lastReq+3 || next >= s.total || r.planEnd > 0 && next >= r.planEnd ||
		!s.canChangeEncodeQualityLocked(r.track, next, r.planEnd) {
		return
	}
	// Continue from the first unpublished segment. A seek or rendition
	// request racing this restart still has normal ownership priority.
	d := lowerEncodeDecision(r.spec, height, lowerQualityForSpeed)
	if s.capacityDecisions == nil {
		s.capacityDecisions = make(map[int]core.Decision)
	}
	s.capacityDecisions[r.track] = d
	if s.container == ContainerMPEGTS {
		if s.liveDiscontinuities == nil {
			s.liveDiscontinuities = make(map[int]bool)
		}
		s.liveDiscontinuities[next] = true
		s.playlist = nil
	}
	s.log.Info(d.Reason, "measuredSpeed", speed, "encoder", key.encoder, "height", d.MaxHeight, "segment", next)
	if err := s.startRunForLocked(next, false, d.Reason); err != nil {
		s.log.Warn("could not continue Auto quality", "segment", next, "err", err)
	}
}

func (s *Session) encodeQualityPinnedLocked(track int) bool {
	// A VOD HLS request selects a published rendition. Capacity and speed
	// can change its encoder, but only admission can change its quality.
	return s.fixedHLSEncodeQualityLocked() || s.qualityPinned || !s.adaptiveHLS && track != 0
}

func (s *Session) fixedHLSEncodeQualityLocked() bool {
	return !s.isDASH() && !s.liveInput
}

func (s *Session) canChangeEncodeQualityLocked(track, segment, end int) bool {
	if s.isDASH() || s.contract != nil || s.sourceLimitPicture != nil || s.staticTSQuality ||
		s.container != ContainerFMP4 && s.container != ContainerMPEGTS {
		return false
	}
	if track < 0 || track >= len(s.done) {
		return true
	}
	// A seek may restart into a range that was already published with a
	// different decoder configuration. Keep that range on its own clock.
	for n := range s.done[track] {
		if n >= segment && (end <= 0 || n < end) {
			return false
		}
	}
	return true
}

func (r *run) trackEncodeSpeed(cmd Command) {
	if !r.spec.Decision.EncodesVideo(r.spec.Info) || r.spec.LiveInput || r.spec.ArchiveInput ||
		r.rtx || r.spec.FastStart {
		return
	}
	r.speedCommand = cmd
	r.speedReservation = cmd.hardwareReservation
	if process, ok := r.proc.(*hardwareProcess); ok {
		r.speedReservation = process.reservation
	}
}

// Evaluate the ordinary route for this particular rendition, rather than
// inheriting the base's speed or height. Consult calibration without starting it.
func (s *Session) ladderSpeedAdmittedLocked(track int) bool {
	admission, _ := s.ladderRungSpeedLocked(track)
	return admission >= ladderAdmissionSpeed
}

// ladderRungSpeedLocked returns the policy value and the actual speed evidence.
// Admission can use a default or hysteresis even when neither is a speed estimate.
func (s *Session) ladderRungSpeedLocked(track int) (admission, estimate float64) {
	d := s.rungs[track].decision
	if !d.EncodesVideo(s.info) || s.m == nil || s.liveInput {
		return ladderAdmissionSpeed, 0
	}
	if sample, ok := s.ladderSpeeds[s.videoTrackForRung(track)]; ok {
		if sample.admission >= ladderWithdrawalSpeed {
			return max(sample.admission, ladderAdmissionSpeed), sample.estimate
		}
		return sample.admission, sample.estimate
	}
	if override, ok := s.capacityDecisions[s.videoTrackForRung(track)]; ok {
		d = override
	} else if track == 0 && d.ToneMap && s.toneMapRunHeight > 0 {
		d.MaxHeight = s.toneMapRunHeight
	}
	return s.ladderDecisionSpeedLocked(d)
}

func (s *Session) ladderDecisionSpeedLocked(d core.Decision) (admission, estimate float64) {
	root := s.hardware()
	spec := runSpec{Info: s.info, Decision: d, Protocol: s.proto, AdaptiveHLS: s.adaptiveHLS}
	for _, device := range root.devices() {
		spec.Accel, spec.Features = device.hw, s.featuresForLocked(device)
		if s.forceCPU || !spec.usesHW() || graphFailure(spec) != nil {
			continue
		}
		if speed := s.m.measuredEncodeSpeed(spec, continuationCommand(spec)); speed > 0 {
			return speed, speed
		}
		if key, ok := vaapiToneKeyForState(device, spec); ok {
			speed := s.m.ladderToneSpeed(device, spec, key, s.hardwareSessionID())
			return speed, max(0, speed)
		}
		// Routes without calibration retain the existing graph-based estimate
		// until progress gives a measurement.
		return ladderAdmissionSpeed, 0
	}
	spec.Accel, spec.Features = core.HWAccel{Name: AccelNone}, s.featuresForLocked(root)
	if s.m.opts.hardwareOnly || graphFailure(spec) != nil {
		return 0, 0
	}
	if speed := s.m.measuredEncodeSpeed(spec, continuationCommand(spec)); speed > 0 {
		return speed, speed
	}
	return ladderAdmissionSpeed, 0
}
