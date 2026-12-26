package playback

import (
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// TrackRawAdapterDelivery joins raw responses for the same ticket variant.
// The handler owns the reader and its lifetime. This session only tracks delivery
// and client progress, so it does not reserve a source or change byte serving.
func (m *Manager) TrackRawAdapterDelivery(viewer *core.Viewer, title *core.Title, caps core.ClientCaps, duration time.Duration) (write func(int), done func()) {
	now := m.now()
	id := identity{userID: viewer.ID, clientID: caps.ClientID, key: title.Key, surface: m.playbackSurface(string(caps.Protocol))}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, nil
	}
	s := m.byIdent[id]
	created := s == nil
	if created {
		s = newSession(randomID(16), id, viewer, caps, title, "", now)
		s.decision = core.DecisionDirectPlay
		s.decisionAudioCopy = true
		s.rawTicket = true
		s.rawTicketDuration = duration
		s.registered = true
		m.sessions[s.id], m.byIdent[id] = s, s
	}
	s.activeReads.Add(1)
	m.mu.Unlock()
	if created {
		m.emitEvent("start", s, nil)
		m.reg.poke()
	}
	return func(n int) { s.recordMediaBytes(n, m.now()) }, func() {
		s.activeReads.Add(-1)
		m.reg.poke()
	}
}

type adapterTimelineReport struct {
	deviceName string
	duration   time.Duration
}

// ReportAdapterTicketProgress routes a ticket's timeline through the same
// progress handling used by native players. A ticket can open several parts or
// byte variants, so prefer the one most recently delivering media.
func (m *Manager) ReportAdapterTicketProgress(viewer int64, key core.RatingKey, protocol core.Protocol, prefix string, position, duration time.Duration, state, deviceName string) (*core.PlaySession, error) {
	if prefix == "" {
		return nil, core.ErrNotFound
	}
	m.mu.Lock()
	var best *session
	var lastMedia time.Time
	for _, s := range m.sessions {
		if s.ident.userID != viewer || s.ident.key != key || s.caps.Protocol != protocol || !strings.HasPrefix(s.ident.clientID, prefix) {
			continue
		}
		s.mu.Lock()
		at := s.lastMediaAt
		s.mu.Unlock()
		if best == nil || at.After(lastMedia) || at.Equal(lastMedia) && s.startedAt.After(best.startedAt) {
			best, lastMedia = s, at
		}
	}
	m.mu.Unlock()
	if best == nil {
		return nil, core.ErrNotFound
	}
	m.applyPlaybackProgress([]*session{best}, best, position, state, false, &adapterTimelineReport{deviceName: deviceName, duration: duration})
	return best.snapshot(m.now()), nil
}
