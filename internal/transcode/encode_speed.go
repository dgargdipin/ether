package transcode

import (
	"math"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

const (
	speedSampleWindow = 2 * time.Second
	speedSampleTTL    = 3 * time.Minute
	slowEncodeSpeed   = 0.95
)

// A sample belongs to a specific encoding workload and the load observed while
// producing it. An idle device or an SDR encode cannot qualify a busy HDR run.
type encodeSpeedKey struct {
	device, encoder, inputCodec, inputFormat string
	inputWidth, inputHeight, width, height   int
	fps, cpuLoad, otherGPU                   int
	tenBit, toneMap, burn, hardwareDecode    bool
}

type encodeSpeedSampler struct {
	key       encodeSpeedKey
	baseline  Progress
	slow      int
	checkedAt time.Time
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
		toneMap: spec.Decision.ToneMap, burn: spec.Decision.BurnSubtitles, hardwareDecode: hasHardwareDecode(cmd.Args),
	}
	if runner, ok := m.runner.(hardwareRunner); ok && device != "" {
		key.otherGPU = runner.gate.otherLoad(device, held)
	}
	if m.opts.cpuLoad != nil {
		// Round CPU load into bands so normal jitter does not invalidate samples.
		key.cpuLoad = int(m.opts.cpuLoad() / 25)
	}
	return key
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
	r.progressMu.Lock()
	p := r.progress
	r.progressMu.Unlock()
	if p.Ended || p.Speed <= 0 || p.Updated.Sub(r.started) < speedSampleWindow || time.Since(p.Updated) > 2*speedSampleWindow {
		*sample = encodeSpeedSampler{}
		return
	}
	if p.Frame <= 0 || !p.Updated.After(sample.checkedAt) {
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
	if speed <= 0 || elapsed > 3*speedSampleWindow {
		sample.slow = 0
		return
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
	// On a non-adaptive ladder the client requests the rendition itself.
	return s.qualityPinned || !s.adaptiveHLS && track != 0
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
