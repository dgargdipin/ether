package livetv

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// closeBroadcasts joins capacity-driven cleanup after the service context
// has been canceled, then closes the remaining broadcasts.
func (s *Service) closeBroadcasts() {
	s.broadcastReclaimMu.Lock()
	defer s.broadcastReclaimMu.Unlock()
	s.broadcasts.close()
}

func (s *Service) reclaimBroadcastCapacity(ctx context.Context, group string) {
	if !s.broadcastReclaimMu.TryLock() {
		return
	}
	life := s.serviceContext()
	if ctx.Err() != nil || life.Err() != nil {
		s.broadcastReclaimMu.Unlock()
		return
	}
	// Session cleanup can report stats or wait for a broadcast's decoder.
	// Encoder admission waits only as long as its bounded reclaim context.
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer s.broadcastReclaimMu.Unlock()
		s.reclaimAbandonedBroadcastViewers(group)
		s.broadcasts.yieldIdleForCapacity(ctx, nil)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// reclaimAbandonedBroadcastViewers claims stale viewer leases under the same
// lock that records requests. Tuning sessions and in-flight media stay attached.
func (s *Service) reclaimAbandonedBroadcastViewers(group string) bool {
	now := s.clockNow()
	s.mu.Lock()
	type abandoned struct {
		session *session
		idle    time.Duration
	}
	var stale []abandoned
	for id, ss := range s.sessions {
		if !ss.mu.TryLock() {
			continue
		}
		// Live playback normally expires after 30 seconds. Use the existing
		// 45-second direct-play window as extra grace on the admission path.
		idle := min(now.Sub(ss.last), now.Sub(ss.lastControl))
		if !ss.closed && ss.ready && ss.broadcast != nil && ss.activeReads.Load() == 0 &&
			!ss.caps.Download && (group == "" || ss.caps.MultiviewGroup == group) &&
			idle >= core.PlayingEvidenceWindowDirect && s.sessionLivenessLocked(ss, now).Expired {
			ss.closed = true
			delete(s.sessions, id)
			stale = append(stale, abandoned{ss, idle})
		}
		ss.mu.Unlock()
	}
	s.mu.Unlock()
	for _, entry := range stale {
		ss := entry.session
		ss.cancelWork()
		ss.mu.Lock()
		s.sessionLog(ss).Info("reclaimed abandoned encoder session", "idle", entry.idle.Round(time.Second))
		ss.releaseClosedLocked(s, true, false)
		if s.o.SessionExpired != nil {
			s.o.SessionExpired(ss.info.ID)
		}
	}
	if len(stale) > 0 {
		s.notifySessionsChanged()
	}
	return len(stale) > 0
}
