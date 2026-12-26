package playback

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/debrid"
)

func (m *Manager) protectPlayTrial(s *session) func(debrid.Payload) bool {
	return func(p debrid.Payload) bool {
		if m.ownerChoiceCovers(s, p.ReleaseID) {
			return true
		}
		if cache, ok := m.deps.Cache.(interface {
			EvictionTarget(string) (string, []string, bool, error)
		}); ok {
			_, pins, _, err := cache.EvictionTarget(p.ReleaseID)
			return err != nil || slices.Contains(pins, "owner")
		}
		return false
	}
}

func (m *Manager) finishPlayTrials(s *session, g *generation) {
	if s.trials == nil {
		return
	}
	s.mu.Lock()
	firstSourceDelivered := s.mediaDeliveredLocked() && s.failovers == 0
	s.mu.Unlock()
	var winner *generation
	if g != nil && g.res != nil && (g.historyRecorded.Load() || firstSourceDelivered) {
		winner = g
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// A stopped session cancels in-progress swaps. Wait until their
		// candidate cleanup has run before retiring their provider items.
		if lock(ctx, s.failSem) == nil {
			unlock(s.failSem)
		}
		if winner != nil {
			s.trials.Finish(winner.res.NZB, winner.src)
		} else {
			s.trials.Finish(nil, nil)
		}
	}()
}
