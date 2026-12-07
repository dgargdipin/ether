package transcode

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type reclaimCandidate struct {
	life   *encoderLifetime
	access time.Time
	claim  func(time.Time) (time.Duration, bool)
}

func (l *encoderLifetime) holdsVideoSlot() bool {
	return l != nil && (l.encoding.Load() || l.runs.Load() > 0)
}

// SetLiveEncoderReclaimer lets shared broadcast outputs participate in HLS
// admission. Broadcast starts reclaim their own viewers after releasing the
// rendition start lock.
func (m *Manager) SetLiveEncoderReclaimer(reclaim func(context.Context, string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reclaimLive = reclaim
}

// reclaimAbandonedLocked temporarily releases m.mu while claiming and draining
// idle output. Callers retain their place in the admission queue and recheck
// capacity under m.mu. Downloads and raw job permits never enter these registries.
func (m *Manager) reclaimAbandonedLocked(ctx context.Context, group, except string, reclaimLive bool) {
	now := m.now()
	cutoff := now.Add(-core.PlayingEvidenceWindowHLS)
	groupFull := m.groupEncodingCountLocked(group) >= maxMultiviewGroupEncoders
	var candidates []reclaimCandidate
	eligible := func(l *encoderLifetime) bool {
		return l.holdsVideoSlot() && (!groupFull || l.multiviewGroup == group)
	}
	for id, s := range m.sessions {
		if id != except && eligible(s.encoder) {
			candidates = append(candidates, reclaimCandidate{s.encoder, s.LastAccess(), s.claimAbandoned})
		}
	}
	for _, h := range m.httpSessions {
		if eligible(h.life) {
			// HTTP access is guarded by its session mutex, which may be held
			// by a process start. Take the snapshot after releasing m.mu.
			candidates = append(candidates, reclaimCandidate{h.life, time.Time{}, h.claimAbandoned})
		}
	}
	reclaim := m.reclaimLive
	if !reclaimLive {
		reclaim = nil
	}
	if len(candidates) == 0 && reclaim == nil {
		return
	}
	m.mu.Unlock()
	defer m.mu.Lock()
	slices.SortFunc(candidates, func(a, b reclaimCandidate) int { return a.access.Compare(b.access) })

	// Bound the entire drain attempt, including slow input retirement. A
	// sealed lifetime still holds its slot until the existing cleanup proves
	// its process and input have retired.
	drain, cancel := context.WithTimeout(ctx, min(m.encoderWait(), 2*time.Second))
	defer cancel()
	for _, c := range candidates {
		if drain.Err() != nil {
			return
		}
		if c.access.After(cutoff) {
			continue
		}
		idle, claimed := c.claim(now)
		if !claimed {
			continue
		}
		select {
		case <-c.life.done:
			if c.life.legacyResult() == nil {
				m.log.Info("reclaimed abandoned encoder session", "session", c.life.id, "idle", idle.Round(time.Second))
			}
		case <-drain.Done():
			return
		}
		m.mu.Lock()
		full := m.transcodeFullLocked(group, except)
		m.mu.Unlock()
		if !full {
			return
		}
	}
	if reclaim != nil && drain.Err() == nil {
		liveGroup := ""
		if groupFull {
			liveGroup = group
		}
		reclaim(drain, liveGroup)
	}
}

func (s *Session) claimAbandoned(now time.Time) (time.Duration, bool) {
	if !s.mu.TryLock() {
		return 0, false
	}
	defer s.mu.Unlock()
	idle, pauseExpired := s.idleFor(now)
	if s.closed || s.mediaReads.Load() != 0 || idle < core.PlayingEvidenceWindowHLS ||
		!pauseExpired || !s.encoder.holdsVideoSlot() || !s.encoder.seal() {
		return 0, false
	}
	s.closed = true
	return idle, true
}

func (s *httpSession) claimAbandoned(now time.Time) (time.Duration, bool) {
	if !s.mu.TryLock() {
		return 0, false
	}
	defer s.mu.Unlock()
	idle := now.Sub(s.lastAccess)
	if s.closed || idle < core.PlayingEvidenceWindowHLS || s.busyLocked() ||
		!s.life.holdsVideoSlot() || !s.life.seal() {
		return 0, false
	}
	// The owned HTTP detach handles the pipe, process and registry entry.
	s.closed = true
	return idle, true
}
