package playback

import (
	"context"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

func (g *generation) usesUsenet() bool {
	return g != nil && g.res != nil && strings.EqualFold(sourceOrigin(g.src, g.res.Release), "usenet")
}

func (m *Manager) usenetCountLocked(id identity) int {
	active := len(m.usenetClaims)
	now := m.now()
	for _, s := range m.sessions {
		if _, claimed := m.usenetClaims[s]; claimed || replacesViewingUnit(id, s.ident) {
			continue
		}
		if m.sessionCountsForLimit(s, now) && s.current().usesUsenet() {
			active++
		}
	}
	return active
}

// claimUsenetStream admits the selected source before it becomes visible to
// clients. Preparations and probes can try any transport while the NNTP pool
// enforces the actual socket ceiling.
func (m *Manager) claimUsenetStream(ctx context.Context, s *session, g *generation) (func(), error) {
	noop := func() {}
	if !g.usesUsenet() || s.current().usesUsenet() {
		return noop, nil
	}
	cfg := m.config()
	if cfg.Server.MaxStreams > 0 {
		return noop, nil
	}
	limit := ServerStreamLimit(cfg, m.opts.ConnectionsPerStream)
	if limit == 0 {
		return noop, nil
	}
	if m.reg != nil {
		m.reg.usenetMu.Lock()
		defer m.reg.usenetMu.Unlock()
	}
	m.mu.Lock()
	active := m.usenetCountLocked(s.ident)
	if active >= limit {
		m.mu.Unlock()
		m.emitConcurrencyExceeded(&s.user, s.caps, s.ident.key, limit, active)
		return nil, &core.ServerStreamLimitError{Limit: limit}
	}
	if m.usenetClaims == nil {
		m.usenetClaims = make(map[*session]struct{})
	}
	m.usenetClaims[s] = struct{}{}
	m.mu.Unlock()
	release := sync.OnceFunc(func() {
		m.mu.Lock()
		delete(m.usenetClaims, s)
		m.mu.Unlock()
		m.reg.poke()
	})
	if m.reg != nil {
		if err := m.reg.admit(ctx, &s.user, s.ident, usenetClaim(s), 0, active, 0, limit); err != nil {
			release()
			m.emitConcurrencyExceeded(&s.user, s.caps, s.ident.key, limit, active)
			return nil, err
		}
	}
	return release, nil
}

func usenetClaim(s *session) unitRow {
	return unitRow{id: "usenet/" + s.id, user: s.ident.userID, client: clusterClientID(s.ident), kind: unitUsenetClaim}
}
