package resolver

import (
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// poolRevision is the digest of the pool a resolve ranked, valid while the
// search it came from would still be served from cache.
type poolRevision struct {
	rev     string
	expires time.Time
}

// notePoolRevision records the digest of the releases a complete resolve
// ranked for a title: indexer, feed, library, pinned and rescue releases
// alike, so a release arriving through any of them changes it.
func (s *Service) notePoolRevision(key core.RatingKey, pool []core.Release) string {
	if key == 0 || len(pool) == 0 {
		return ""
	}
	ids := make([]string, 0, len(pool))
	for _, r := range pool {
		ids = append(ids, r.ID)
	}
	rev := core.DigestCandidateIDs(ids)
	s.mu.Lock()
	defer s.mu.Unlock()
	boundMap(s.poolRevisions, maxSearchCache, func(e poolRevision) bool { return !s.now().Before(e.expires) })
	s.poolRevisions[key] = poolRevision{rev: rev, expires: s.now().Add(s.searchTTL())}
	return rev
}

// CandidateRevision names the candidate pool the resolver last ranked for a
// title, from a complete search. It changes when a release appears or
// disappears from any source the resolver ranks, so a verdict keyed on it goes
// stale with the pool. It never searches or reads the library; ok is false
// when no complete, unexpired resolve recorded one, and callers must then not
// reuse or save a verdict.
func (s *Service) CandidateRevision(t *core.Title) (string, bool) {
	if t == nil {
		return "", false
	}
	s.mu.RLock()
	e, ok := s.poolRevisions[t.Key]
	s.mu.RUnlock()
	if !ok || !s.now().Before(e.expires) {
		return "", false
	}
	return e.rev, true
}

func (s *Service) dropPoolRevision(key core.RatingKey) {
	s.mu.Lock()
	delete(s.poolRevisions, key)
	s.mu.Unlock()
}

// currentRescuePool checks the auxiliary search cache without querying an
// indexer. Rescue results are merged into the primary pool when discovered.
func (s *Service) currentRescuePool(req core.SearchRequest) bool {
	if _, ok := s.indexer.(rescueSearcher); !ok {
		return true
	}
	if req.Fresh {
		return false
	}
	key := searchCacheKey(req) + "|rescue"
	s.mu.RLock()
	entry, ok := s.searchCache[key]
	s.mu.RUnlock()
	return ok && s.now().Before(entry.expires) && entry.serves(req)
}

// settledCandidateChecks rejects a resolve that skipped past an unsettled
// source check before returning another release.
func settledCandidateChecks(candidates []CandidateTrace) bool {
	for _, candidate := range candidates {
		if candidate.Attempted && candidate.Rejected &&
			!errors.Is(candidate.err, core.ErrReleaseIdentity) && !permanentFailure(candidate.err) && (candidate.HealthChecked || !permanentGrabFailure(candidate.err)) {
			return false
		}
	}
	return true
}
