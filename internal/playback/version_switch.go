package playback

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

func (m *Manager) checkVersionSwitchLocked(active string, next identity) error {
	if m.draining {
		return errDraining
	}
	current := m.sessions[active]
	if current == nil || current.ident.key != next.key || !replacesViewingUnit(next, current.ident) {
		return core.ErrNotAvailable
	}
	return nil
}

func (m *Manager) releaseReservation(ctx context.Context, id identity) {
	m.mu.Lock()
	localOnly := m.reservations[id].localOnly
	m.unreserveLocked(id)
	m.mu.Unlock()
	if !localOnly {
		m.reg.pokeContext(ctx)
	}
}

// ReserveVersionSwitch checks viewing capacity when a prepared source is
// ready to take over. The broker holds the reservation through the handover.
func (m *Manager) ReserveVersionSwitch(ctx context.Context, id, active string) (func(), error) {
	noop := func() {}
	if id == active {
		return noop, nil
	}
	m.mu.Lock()
	s := m.sessions[id]
	if s == nil {
		m.mu.Unlock()
		return nil, core.ErrNotAvailable
	}
	s.mu.Lock()
	staged, caps := s.switchFrom != "", s.caps
	s.mu.Unlock()
	err := m.checkVersionSwitchLocked(active, s.ident)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if !staged {
		return noop, nil
	}
	claim := s.ident
	claim.versionHandover = true
	if err := m.reserve(ctx, &s.user, caps, claim); err != nil {
		return nil, err
	}
	release := func() { m.releaseReservation(ctx, claim) }
	if !s.current().usesUsenet() {
		return release, nil
	}
	usenet, err := m.claimUsenetSlot(ctx, s)
	if err != nil {
		release()
		return nil, err
	}
	return func() {
		usenet()
		release()
	}, nil
}
