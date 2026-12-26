package transcode

import (
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

const (
	coldOpeningEncodeBudget   = 4 * time.Second
	cachedOpeningEncodeBudget = 750 * time.Millisecond
	openingSpeedLifetime      = 30 * time.Minute
)

// Match observed starts to the source, encoder route and work required by
// the candidate. Tone-map benchmarks do not exercise the HDR burn-in graph.
type openingSpeedKey struct {
	source                    string
	hardware                  *hardwareState
	route                     hardwareRoute
	encoder, container, audio string
	width, height, kbps       int
	subtitle, audioStream     int
	audioCopy, softwareDecode bool
	buffered                  bool
	rate                      rateControl
	hevcLevel                 int
	duration                  time.Duration
}

type openingSpeedSample struct {
	at      time.Time
	elapsed time.Duration
}

type openingSpeeds struct {
	mu      sync.Mutex
	samples *lru.Cache[openingSpeedKey, openingSpeedSample]
}

func (c *openingSpeeds) record(key openingSpeedKey, at time.Time, elapsed time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.samples == nil {
		c.samples = lru.New(lru.Options[openingSpeedKey, openingSpeedSample]{MaxEntries: 128})
	}
	c.samples.Add(key, openingSpeedSample{at: at, elapsed: elapsed})
}

func (c *openingSpeeds) recent(key openingSpeedKey) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.samples == nil {
		return 0
	}
	sample, ok := c.samples.Get(key)
	if !ok || time.Since(sample.at) > openingSpeedLifetime {
		return 0
	}
	return sample.elapsed
}

func (s *Session) hdrBurnInOpeningSpeedKey(spec runSpec, hw *hardwareState, duration time.Duration) openingSpeedKey {
	d := spec.Decision
	if s.openingSource == "" || duration <= 0 || d.VideoCopy || d.VideoCodec != "hevc" ||
		!d.BurnSubtitles || enhancementSelected(d) || OutputDynamicRange(spec.Info, d) != rangeHDR10 {
		return openingSpeedKey{}
	}
	picture := planPicture(spec, spec.Info.Video(), d.VideoCodec)
	encoder, _ := spec.videoEncoder()
	if encoder == "" || encoder == "libx264" {
		return openingSpeedKey{}
	}
	return openingSpeedKey{
		source: s.openingSource, hardware: hw, route: routeFor(spec.Accel),
		encoder: encoder, container: d.Container, audio: d.AudioCodec,
		width: picture.w, height: picture.h, kbps: d.BitrateKbps,
		subtitle: d.SubtitleStream, audioStream: d.AudioStream, audioCopy: d.AudioCopy,
		softwareDecode: spec.SoftwareDecode, rate: spec.Rate, hevcLevel: spec.AdaptiveHEVCLevel,
		buffered: s.openingBufferedUntil > 0 && s.openingBufferedUntil >= spec.Start+duration,
		duration: duration,
	}
}

func (s *Session) canPrimeMeasuredHDRLocked(candidate core.HLSRung) bool {
	if s.m == nil || s.openingSource == "" || s.plan == nil || s.forceCPU || s.speculative || s.archiveInput ||
		s.plan.ModeAt(s.startupSegment) != ModeTranscode || candidate.VideoCopy ||
		candidate.DynamicRange != rangeHDR10 {
		return false
	}
	track := s.rungTrack(candidate.ID)
	if track < 0 || s.isDASH() {
		return false
	}
	hw := s.hardware()
	plan := s.trackRatePlanLocked(track, s.decision, s.budgetCapKbps, s.budgetRung, steadyTrackPlan)
	s.boundHLSRateLocked(track, s.startupSegment, &plan.runPlan)
	spec := runSpec{
		Info: s.info, Decision: plan.decision, Accel: hw.hw, Start: s.segStart(s.startupSegment),
		Features: s.featuresForLocked(hw), SoftwareDecode: s.softwareDecode,
		Protocol: core.ProtocolHLS, AdaptiveHLS: s.adaptiveHLS,
		AdaptiveHEVCLevel: s.rungs[track].hevcLevel,
		Rate:              plan.rate,
	}
	s.m.guardDecode(&spec, s.releaseID)
	key := s.hdrBurnInOpeningSpeedKey(spec, hw, s.plan.Dur(s.startupSegment))
	if key.source == "" {
		return false
	}
	// Leave room for fetching and decoding the fragment within the TTFF
	// targets. Buffered source bytes still need to be encoded.
	budget := coldOpeningEncodeBudget
	if key.buffered {
		budget = cachedOpeningEncodeBudget
	}
	elapsed := s.m.openingSpeeds.recent(key)
	qualified := elapsed > 0 && elapsed <= budget
	if s.log != nil {
		s.log.Debug("HDR burn-in opening speed", "rendition", candidate.ID, "width", key.width, "height", key.height,
			"encoder", key.encoder, "cached_input", key.buffered, "sample_found", elapsed > 0,
			"sample_ms", elapsed.Milliseconds(), "budget_ms", budget.Milliseconds(), "qualified", qualified)
	}
	return qualified
}
