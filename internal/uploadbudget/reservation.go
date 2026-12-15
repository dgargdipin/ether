package uploadbudget

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type openingDemand struct {
	kbps      int
	playID    string
	expiresAt time.Time
}

// Reservation holds expected upload demand until playback takes over. A
// broker plan owns it until it opens, expires, or is cancelled.
type Reservation struct {
	manager *Manager
}

type reservationKey struct{}

// Context lets a second admission check during Open exclude its own plan.
func (r *Reservation) Context(ctx context.Context) context.Context {
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, reservationKey{}, r)
}

// Update sets the expected output bitrate and refreshes the plan deadline.
// Once a plan opens, playID identifies the actual playback that replaces it.
func (r *Reservation) Update(kbps int, playID string, ttl time.Duration) {
	if r == nil {
		return
	}
	m := r.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	if demand, ok := m.opening[r]; ok {
		if kbps > 0 {
			demand.kbps = kbps
		}
		demand.playID = playID
		demand.expiresAt = m.now().Add(ttl)
		m.opening[r] = demand
	}
}

func (r *Reservation) Release() {
	if r == nil {
		return
	}
	m := r.manager
	m.mu.Lock()
	delete(m.opening, r)
	m.mu.Unlock()
}

// Caller holds m.mu. Playing and paused sessions have replaced their
// opening estimates even though paused sessions contribute no live demand.
func (m *Manager) pruneOpeningLocked(sessions []*core.PlaySession, now time.Time) {
	played := make(map[string]bool, len(sessions))
	for _, ps := range sessions {
		if core.SessionActiveStream(ps) || core.SessionPaused(ps) {
			played[ps.ID] = true
		}
	}
	for r, demand := range m.opening {
		if !now.Before(demand.expiresAt) || played[demand.playID] {
			delete(m.opening, r)
		}
	}
}
