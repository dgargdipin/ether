package playback

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

type plexDecisionTracks struct {
	source     *generation
	sessionID  string
	playbackID string
}

// NoteDecisionTracks binds a successful GET response to its local source
// generation. An interrupted response invalidates any evidence it replaced.
func (m *Manager) NoteDecisionTracks(ctx context.Context, decided *core.PlaySession, sessionID, playbackID string, written bool) {
	if decided == nil || decided.Source == nil || !core.PlexDecision(ctx) || core.PlexDecisionHEAD(ctx) {
		return
	}
	s := m.lookup(decided.ID)
	if s == nil || s.ident.decisionHead || s.decisionSelectionVersion == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if g := s.cur; !s.closed && s.decisionPending.Load() && g != nil && g.n == decided.SourceGeneration {
		s.decisionTracks = plexDecisionTracks{}
		if written && ctx.Err() == nil {
			s.decisionTracks = plexDecisionTracks{source: g, sessionID: sessionID, playbackID: playbackID}
		}
	}
}

// RememberStoppedDecisionTracks is called only for the authenticated Plex
// universal stop. Keep the selected file and its track facts in the existing
// source cache. Delivery remains responsible for watch and resolver history.
func (m *Manager) RememberStoppedDecisionTracks(ctx context.Context, id, sessionID, playbackID string) {
	m.mu.Lock()
	s := m.sessions[id]
	if m.closed || s == nil || (m.byIdent[s.ident] != s && (!s.hasAlias || m.byIdent[s.alias] != s)) {
		m.mu.Unlock()
		return
	}
	s.mu.Lock()
	g := s.cur
	if g == nil || s.decisionTracks != (plexDecisionTracks{source: g, sessionID: sessionID, playbackID: playbackID}) ||
		!s.decisionPending.Load() || s.startupFailed || s.startupDeliveryInterrupted || s.inputFailureReason != "" ||
		g.res == nil || len(g.res.NZB) == 0 || (core.IsExplicitVersionSlotSelector(s.prefer) && !g.res.MatchesVersion(s.prefer)) {
		s.mu.Unlock()
		m.mu.Unlock()
		return
	}
	s.decisionTracks = plexDecisionTracks{}
	rec := resumeRecord{
		userID:           s.ident.userID,
		key:              s.ident.key,
		release:          g.res.Release,
		profile:          s.profileKey,
		originalLanguage: s.originalLanguage,
		versionSelector:  resumeVersionSelector(s, g),
		size:             g.src.Size(),
		healthVerified:   g.res.HealthVerified,
		updatedAt:        s.startedAt,
		selectionVersion: s.decisionSelectionVersion,
	}
	nzb, info := g.res.NZB, g.infoSnapshot()
	s.mu.Unlock()
	m.beginResumeSave()
	m.mu.Unlock()
	defer m.endResumeSave()

	facts, ok := persistedProbeFacts(info)
	if !ok || facts.Size != rec.size || !m.resumeSourceAllowed(rec.release) {
		return
	}
	rec.duration = facts.Duration
	hash := nzbHash(nzb)
	// A peer may already have saved delivery for a newer source. Check before
	// publishing the local copy; the bundle transaction also checks ordering.
	current, err := m.resume.get(ctx, rec.userID, rec.key)
	if err != nil || ctx.Err() != nil || (current != nil && !rec.supersedes(hash, current.order(current.nzbHash))) {
		return
	}
	if m.resume.noteLive(rec, nzb, &probeCache{releaseID: rec.release.ID, info: facts, nzbHash: hash, needsAugment: true}) == 0 {
		return
	}
	if err := m.storePlayingResume(ctx, rec, nzb, facts); err != nil {
		m.resume.discardLive(rec, hash)
		m.log.Warn("save stopped Plex decision tracks failed", "key", rec.key, "err", err)
	}
}
