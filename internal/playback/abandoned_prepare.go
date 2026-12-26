package playback

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// holdAbandonedPrepareLocked retains the most recent compatible completed
// Plex preparation while the retry tries its own selection. Caller holds m.mu.
func (m *Manager) holdAbandonedPrepareLocked(ctx context.Context, id identity, current *flight, caps core.ClientCaps, prefer string, exact bool) *flight {
	now := time.Now()
	var prior *flight
	for f, key := range m.abandonedPrepares {
		oldID := key.id
		if f == current || oldID.userID != id.userID || oldID.clientID != id.clientID ||
			oldID.key != id.key || oldID.surface != id.surface || !now.Before(f.abandonDeadline) {
			continue
		}
		select {
		case <-f.done:
		default:
			continue
		}
		s := f.sess
		if f.err != nil || s == nil || s.caps.Protocol != "plex" || s.claimed || m.sessions[s.id] != s || !m.sessionFitsSelection(ctx, s, caps, prefer, exact) {
			continue
		}
		if prior == nil || f.abandonDeadline.After(prior.abandonDeadline) {
			prior = f
		}
	}
	if prior != nil {
		prior.fallbackWaiters++
	}
	return prior
}

func (m *Manager) releaseAbandonedPrepare(f *flight) {
	m.mu.Lock()
	f.fallbackWaiters--
	key, tracked := m.abandonedPrepares[f]
	expired := tracked && f.fallbackWaiters == 0 && !time.Now().Before(f.abandonDeadline)
	gen := f.abandoned
	m.mu.Unlock()
	if expired {
		m.expireAbandonedFlight(key, f, gen)
	}
}

func canReuseAfterPrepareFailure(err error) bool {
	return errors.Is(err, core.ErrNotAvailable) || errors.Is(err, core.ErrSourceUnavailable) ||
		errors.Is(err, core.ErrMoreCandidates) || errors.Is(err, core.ErrVersionUnavailable) ||
		errors.Is(err, core.ErrArticleMissing) || errors.Is(err, core.ErrArticleCorrupt) ||
		errors.Is(err, context.DeadlineExceeded)
}

func (m *Manager) claimAbandonedPrepare(ctx context.Context, f *flight, id identity, user *core.User, caps core.ClientCaps, prefer string, exact, deferred bool, arrived time.Time) bool {
	s := f.sess
	g := s.current()
	if ctx.Err() != nil || g == nil || permanentSourceFailure(g.sourceFailure()) || m.titleReleaseRejected(ctx, id.key, g.res.Release) ||
		!m.sourceAllowedByAlwaysUsenet(g.res.Release) ||
		!m.ownerPinAllowsRequest(core.ResolveRequest{Title: s.title, Client: caps, User: user, Prefer: prefer}, g.releaseID()) {
		return false
	}
	// The retry's preference decides as Auto would have: a preference inside
	// its failure window is not reused, and while it is eligible another
	// release is claimed only after the preparation fell back from it.
	pref, eligible := m.preferredReleaseRequest(core.ResolveRequest{Title: s.title, Client: caps, User: user, Prefer: prefer})
	if pref != "" {
		s.mu.Lock()
		fellBack := slices.Contains(s.tried, pref) || (s.preferenceFailed && s.preference == pref)
		s.mu.Unlock()
		if (!eligible && g.releaseID() == pref) || (eligible && g.releaseID() != pref && !fellBack) {
			return false
		}
	}

	m.mu.Lock()
	if ctx.Err() != nil || m.closed || m.draining || m.sessions[s.id] != s ||
		(s.claimed && m.byIdent[id] != s) || (m.byIdent[id] != nil && m.byIdent[id] != s) || s.current() != g || m.openFailures[id.key][g.releaseID()] ||
		!m.sessionFitsSelection(ctx, s, caps, prefer, exact) {
		m.mu.Unlock()
		return false
	}
	// A deferred decision must keep the source under the retry's identity so
	// the subsequent start can claim it. Normal admission promotes it now.
	if deferred {
		if m.byIdent[s.ident] == s {
			delete(m.byIdent, s.ident)
		}
		m.byIdent[id] = s
		s.alias, s.hasAlias = id, true
	} else {
		m.promotePreparedLocked(id, s.ident, s, false)
	}
	s.claimed = true
	m.mu.Unlock()
	if pref != "" {
		// As openInitial records it: a claim of another release fell back.
		s.mu.Lock()
		s.notePreferenceLocked(pref, g.releaseID())
		s.mu.Unlock()
	}

	s.setNoVideoTranscode(caps.NoVideoTranscode)
	s.touch(m.now())
	s.mu.Lock()
	s.exp.noteRequest(arrived)
	s.mu.Unlock()
	m.reg.pokeContext(ctx)
	return true
}
