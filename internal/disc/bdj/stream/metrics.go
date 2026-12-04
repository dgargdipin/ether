package stream

import (
	"log/slog"
	"slices"
	"sync"
	"time"
)

const (
	maxPendingInputs  = 64
	maxLatencySamples = 128
	fallbackMatchAge  = 2 * time.Second
)

type pendingInput struct {
	seq    uint64
	sentAt time.Time
}

type pendingFrame struct {
	frameIdx    uint64
	inputSeq    uint64
	inputSentAt time.Time
	overlayAt   time.Time
	frameFedAt  time.Time
}

// latencyTracker tracks exact glass-to-glass latency from viewer input through
// sidecar overlay flush, raw RGBA pipe ingestion, FFmpeg H.264/fMP4 encoding,
// and live HLS fragment publication.
type latencyTracker struct {
	mu  sync.Mutex
	log *slog.Logger

	inputsSent        uint64
	framesRendered    uint64
	segmentsPublished uint64

	pendingInputs []pendingInput
	pendingFrames []pendingFrame
	matchedInput  uint64

	lastInputToOverlay   time.Duration
	lastOverlayToSegment time.Duration
	lastGlassToGlass     time.Duration
	samples              []time.Duration
	sampleCursor         int
	sampleFull           bool
}

func newLatencyTracker() *latencyTracker {
	return &latencyTracker{
		samples: make([]time.Duration, 0, maxLatencySamples),
	}
}

func (t *latencyTracker) RecordInput(seq uint64, sentAt time.Time) {
	if sentAt.IsZero() {
		sentAt = time.Now()
	}
	if t.log != nil {
		t.log.Debug("BD-J menu input relayed", "input", seq, "received_at", sentAt)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.inputsSent++
	t.pendingInputs = append(t.pendingInputs, pendingInput{seq: seq, sentAt: sentAt})
	if len(t.pendingInputs) > maxPendingInputs {
		t.pendingInputs = t.pendingInputs[len(t.pendingInputs)-maxPendingInputs:]
	}
}

// RecordOverlayFlush associates an overlay flush with the originating input
// (either explicitly via inputSeq or by matching the latest unmatched input
// within fallbackMatchAge).
func (t *latencyTracker) RecordOverlayFlush(inputSeq uint64, flushedAt time.Time) (matchedSeq uint64, sentAt time.Time) {
	if flushedAt.IsZero() {
		flushedAt = time.Now()
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if inputSeq > 0 {
		for i := len(t.pendingInputs) - 1; i >= 0; i-- {
			if t.pendingInputs[i].seq == inputSeq {
				sentAt = t.pendingInputs[i].sentAt
				matchedSeq = inputSeq
				// Drop matched and older inputs.
				t.pendingInputs = t.pendingInputs[i+1:]
				break
			}
		}
	} else if len(t.pendingInputs) > 0 {
		latest := t.pendingInputs[len(t.pendingInputs)-1]
		if latest.seq > t.matchedInput && flushedAt.Sub(latest.sentAt) <= fallbackMatchAge {
			matchedSeq = latest.seq
			sentAt = latest.sentAt
			t.pendingInputs = t.pendingInputs[:0]
		}
	}

	if matchedSeq > 0 && !sentAt.IsZero() {
		t.matchedInput = matchedSeq
		if d := flushedAt.Sub(sentAt); d >= 0 {
			t.lastInputToOverlay = d
		}
	}
	return matchedSeq, sentAt
}

// RecordFrameFed records that frameIdx (1-based within the current encoder run)
// was written to FFmpeg stdin. If inputSeq > 0, it queues a latency milestone
// to be closed when the fMP4 fragment carrying frameIdx is published.
func (t *latencyTracker) RecordFrameFed(frameIdx uint64, inputSeq uint64, inputSentAt, overlayAt time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.framesRendered++
	if inputSeq == 0 || inputSentAt.IsZero() {
		return
	}
	if overlayAt.IsZero() {
		overlayAt = time.Now()
	}
	frameFedAt := time.Now()
	if t.log != nil {
		t.log.Debug("BD-J menu input frame fed to encoder", "input", inputSeq, "frame", frameIdx)
	}
	t.pendingFrames = append(t.pendingFrames, pendingFrame{
		frameIdx:    frameIdx,
		inputSeq:    inputSeq,
		inputSentAt: inputSentAt,
		overlayAt:   overlayAt,
		frameFedAt:  frameFedAt,
	})
	if len(t.pendingFrames) > maxPendingInputs {
		t.pendingFrames = t.pendingFrames[len(t.pendingFrames)-maxPendingInputs:]
	}
}

// ResetEncoderRun drops unencoded frame markers when FFmpeg restarts.
func (t *latencyTracker) ResetEncoderRun() {
	t.mu.Lock()
	t.pendingFrames = t.pendingFrames[:0]
	t.mu.Unlock()
}

// RecordFragmentPublished finalizes every pending frame whose index is <= endFrame
// within the current encoder run.
func (t *latencyTracker) RecordFragmentPublished(endFrame uint64, publishedAt time.Time, msn uint64, part int) {
	if publishedAt.IsZero() {
		publishedAt = time.Now()
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	t.segmentsPublished++
	keep := t.pendingFrames[:0]
	for _, pf := range t.pendingFrames {
		if pf.frameIdx <= endFrame {
			if t.log != nil {
				t.log.Debug("BD-J menu input fragment published", "input", pf.inputSeq,
					"received_at", pf.inputSentAt, "flushed_at", pf.overlayAt, "frame_fed_at", pf.frameFedAt,
					"published_at", publishedAt, "msn", msn, "part", part)
			}
			if d := publishedAt.Sub(pf.overlayAt); d >= 0 {
				t.lastOverlayToSegment = d
			}
			if g2g := publishedAt.Sub(pf.inputSentAt); g2g >= 0 {
				t.lastGlassToGlass = g2g
				t.appendSampleLocked(g2g)
			}
		} else {
			keep = append(keep, pf)
		}
	}
	t.pendingFrames = keep
}

func (t *latencyTracker) appendSampleLocked(d time.Duration) {
	if len(t.samples) < maxLatencySamples {
		t.samples = append(t.samples, d)
		return
	}
	t.samples[t.sampleCursor] = d
	t.sampleCursor = (t.sampleCursor + 1) % maxLatencySamples
	t.sampleFull = true
}

func (t *latencyTracker) Snapshot() LatencyMetrics {
	t.mu.Lock()
	defer t.mu.Unlock()

	m := LatencyMetrics{
		InputsSent:           t.inputsSent,
		FramesRendered:       t.framesRendered,
		SegmentsPublished:    t.segmentsPublished,
		LastInputToOverlay:   t.lastInputToOverlay,
		LastOverlayToSegment: t.lastOverlayToSegment,
		LastGlassToGlass:     t.lastGlassToGlass,
		Samples:              len(t.samples),
	}
	if len(t.samples) > 0 {
		sorted := slices.Clone(t.samples)
		slices.Sort(sorted)
		m.P50GlassToGlass = percentile(sorted, 0.50)
		m.P95GlassToGlass = percentile(sorted, 0.95)
	}
	return m
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}
