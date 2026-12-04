package transcode

import (
	"crypto/sha256"
	"encoding/json"
	"io"
	"os"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	replayOpeningCount    = 4
	replayOpeningMaxBytes = 16 << 20
	replayOpeningEntries  = 4
)

type replayOpening struct {
	key      [32]byte
	segments [][]byte
	probe    replayOpeningProbe
}

// Copy-origin and packet observations are properties of the same admitted
// file and opening position. Reuse only successful observations associated
// with completed output, even when preparing a fresh mux run.
type replayProbeKey struct {
	source     string
	videoIndex int
	duration   time.Duration
}

type replayOpeningProbe struct {
	key          replayProbeKey
	origin       *copyOpening
	packetOffset time.Duration
	packets      copyPacketSample
}

func (c *replayOpenings) lookupProbe(key replayProbeKey) (replayOpeningProbe, bool) {
	probe := replayOpeningProbe{key: key}
	if key.source == "" {
		return probe, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := len(c.entries) - 1; i >= 0; i-- {
		if entry := c.entries[i].probe; entry.key == key {
			return entry, true
		}
	}
	return probe, false
}

// A small, process-local cache owns only completed media bytes. A replay
// always gets a new authorization, media namespace, input lease and encoder.
type replayOpenings struct {
	mu      sync.Mutex
	entries []replayOpening
}

func (s *Session) loadReplayOpening(req core.HLSRequest) {
	if req.ReplaySource == "" || s.speculative || req.Resume != nil || req.RecoveryStart != nil ||
		req.FirstSegmentAt != 0 || req.StartOffset != 0 || s.startupSegment != 0 || s.startupSegments > replayOpeningCount ||
		s.proto != core.ProtocolHLS || s.container != ContainerMPEGTS || s.archiveInput || s.liveInput ||
		s.softSubtitleStream != nil || len(s.rungs) == 0 ||
		!s.decision.VideoCopy || s.adaptiveHLS || s.governorOn || s.plan == nil || s.plan.rampSegs > 0 ||
		s.total <= replayOpeningCount {
		return
	}
	d := s.decision
	d.Reason = ""
	var opening [replayOpeningCount + 1]time.Duration
	for n := range opening {
		opening[n] = s.segStart(n)
	}
	encoded, err := json.Marshal(struct {
		Source                                                    string
		Decision                                                  core.Decision
		Opening                                                   [replayOpeningCount + 1]time.Duration
		TextSubtitleStreams                                       []int
		SegmentDuration, OriginLead                               time.Duration
		CopyOrigin, HealTimestamps, ShortOpening, Indexed, Ladder bool
	}{
		req.ReplaySource, d, opening, s.textSubtitleStreams, s.segDur, s.copyOriginLead,
		s.copyOrigin, s.healTimestamps, s.plan.shortOpening, s.plan.keyframed, len(s.rungs) > 1,
	})
	if err != nil {
		s.log.Warn("cannot key replay HLS opening", "err", err)
		return
	}
	s.replayKey = sha256.Sum256(encoded)
	cache := &s.m.replayOpenings
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for _, entry := range cache.entries {
		if entry.key == s.replayKey {
			s.replaySegments = entry.segments
			s.log.Info("reusing completed HLS opening", "segments", len(entry.segments))
			return
		}
	}
}

// Called after retirement has joined all writers and before deleting the
// session directory. No provider reads or extra encoder work are needed.
func (s *Session) saveReplayOpening() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replayKey == ([32]byte{}) || len(s.replaySegments) > 0 || !s.playbackDelivered ||
		s.inputFailed || s.damagedSkips > 0 || s.keepSourceRecord || s.totalFailures > 0 {
		return
	}
	segments := make([][]byte, 0, replayOpeningCount)
	remaining := int64(replayOpeningMaxBytes)
	for n := 0; n < replayOpeningCount; n++ {
		if !s.done[0][n] {
			return
		}
		f, err := os.Open(s.trackSegPath(0, n))
		if err != nil {
			s.log.Warn("cannot retain replay HLS segment", "segment", n, "err", err)
			return
		}
		data, err := io.ReadAll(io.LimitReader(f, remaining+1))
		_ = f.Close()
		remaining -= int64(len(data))
		if err != nil || remaining < 0 || len(data) == 0 {
			s.log.Warn("cannot retain replay HLS opening within byte budget", "segment", n, "err", err)
			return
		}
		segments = append(segments, data)
	}
	cache := &s.m.replayOpenings
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for _, entry := range cache.entries {
		if entry.key == s.replayKey {
			return
		}
	}
	if len(cache.entries) >= replayOpeningEntries {
		copy(cache.entries, cache.entries[1:])
		cache.entries = cache.entries[:len(cache.entries)-1]
	}
	cache.entries = append(cache.entries, replayOpening{key: s.replayKey, segments: segments, probe: s.replayProbe})
}

func (s *Session) replayOpeningActiveLocked(t int) bool {
	return t == 0 && !s.inputFailed && len(s.replaySegments) != 0 && s.wantTrack == 0 && s.runSeq <= 1 &&
		(s.cur == nil || (s.cur.track == 0 && s.cur.startSeg == 0))
}
