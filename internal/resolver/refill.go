package resolver

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	maxSearchRefills   = 2
	searchRefillBudget = 45 * time.Second
	refillRetryDelay   = 5 * time.Minute // after a budget refusal only
)

var (
	_ core.SearchCacheRefiller       = (*Service)(nil)
	_ core.WarmupSearchCacheRefiller = (*Service)(nil)

	errRecentEmptyRefill = errors.New("speculative search skipped after a recent empty answer")
	errSpeculativePaused = errors.New("speculative search paused after a budget refusal")
)

type refillSearchContextKey struct{}
type joinColdDetailRefillKey struct{}

type searchRefill struct {
	done        chan struct{}
	live        *liveSearch
	interactive bool
}

type refillKind int

const (
	refillDetail refillKind = iota
	refillDetailPrefetch
	refillWarmup
	refillContinueWatching
)

// refillMark records a finished detail discovery: no other discovery for
// the title until until; missed reports that it left no search answer.
type refillMark struct {
	until    time.Time
	emptyFor *core.SearchRequest
}

// RefillSearchCache recovers candidates for an open detail page. It never
// waits for capacity or performs resolution, descriptor fetching, health
// checks or provider work.
//
// An open detail page can retry a miss using the bounded detail allowance.
func (s *Service) RefillSearchCache(title *core.Title) <-chan struct{} {
	return s.refillSearchCache(title, refillDetail)
}

// PrefetchSearchCache starts discovery for a playable detail page. Repeated
// page requests reuse recent successes and respect failed-search cooldowns.
func (s *Service) PrefetchSearchCache(title *core.Title) {
	s.refillSearchCache(title, refillDetailPrefetch)
}

// RefillWarmupSearchCache recovers picker candidates for a warm-up reusing
// a remembered source. No viewer is waiting on this work, so it uses the
// unattended share, even when the warm-up originated from a detail page.
func (s *Service) RefillWarmupSearchCache(title *core.Title) <-chan struct{} {
	return s.refillSearchCache(title, refillWarmup)
}

// PrefetchContinuationSearch fills the candidate cache for a recent resume
// or next episode, spending only the unattended search allowance.
func (s *Service) PrefetchContinuationSearch(title *core.Title) <-chan struct{} {
	return s.refillSearchCache(title, refillContinueWatching)
}

func (s *Service) refillSearchCache(title *core.Title, kind refillKind) <-chan struct{} {
	if title == nil || title.Key.IsPluginKey() {
		return nil
	}
	purpose := core.IndexerPurposeDetail
	unattended := kind == refillWarmup || kind == refillContinueWatching
	if unattended {
		purpose = core.IndexerPurposeWarmup
	}
	req := searchRequestFor(title)
	if kind == refillDetail && req.Anime {
		if e, ok := s.getAvailability(s.bgCtx, int64(title.Key)); !ok || e.available {
			s.warmSeaDexForOpen(title, req)
		}
	}
	key := searchCacheKey(req)
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if s.bgClosed {
		return nil
	}
	if refill := s.refills[key]; refill.done != nil {
		return refill.done
	}
	if until, ok := s.speculativeBudgetUntil[purpose]; ok && s.now().Before(until) {
		return nil
	}
	if s.activeLiveSearch(key) != nil || len(s.refills) >= maxSearchRefills {
		return nil
	}
	if kind != refillDetail {
		if mark := s.refillRetryAfter[key]; s.now().Before(mark.until) {
			return nil
		}
		if _, ok := s.peekSearchCache(key); ok {
			return nil
		}
		if unattended {
			if e, ok := s.getAvailability(s.bgCtx, int64(title.Key)); ok && !e.available {
				return nil
			}
		}
	} else if _, cached := s.peekSearchCache(key); cached && !s.searchNeedsRefresh(s.bgCtx, title, req) {
		return nil
	}
	if s.refills == nil {
		s.refills = make(map[string]searchRefill)
	}
	done := make(chan struct{})
	cooloff := s.cooloffFor(title)
	// Publish the live search synchronously before returning so a concurrent
	// play-intent version prober never misses a refill started by a resumed Auto.
	ls := s.beginLiveSearch(req)
	s.refills[key] = searchRefill{done: done, live: ls, interactive: !unattended}
	// Use the service lifetime, not the metadata request or source warm-up.
	searchCtx := core.WithIndexerPurpose(context.WithValue(s.bgCtx, refillSearchContextKey{}, true), core.IndexerPurposeDetail)
	if kind == refillWarmup {
		searchCtx = core.WithCachedIndexerSearch(core.WithUnattendedSearch(core.WithIndexerPurpose(searchCtx, purpose)))
	} else if kind == refillContinueWatching {
		searchCtx = core.WithContinuationSearch(core.WithUnattendedSearch(core.WithIndexerPurpose(searchCtx, purpose)))
	}
	searchCtx = context.WithValue(searchCtx, liveSearchContextKey{}, ls)
	ctx, cancel := context.WithTimeout(searchCtx, searchRefillBudget)
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		var err error
		mark := refillMark{}
		defer func() {
			s.finishLiveSearch(ls, nil)
			cancel()
			s.bgMu.Lock()
			if s.refillRetryAfter == nil {
				s.refillRetryAfter = make(map[string]refillMark)
			}
			boundMap(s.refillRetryAfter, maxSearchCache, func(m refillMark) bool { return !s.now().Before(m.until) })
			next := cooloff
			if errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, errSpeculativePaused) {
				next = refillRetryDelay
			}
			mark.until = s.now().Add(next)
			s.refillRetryAfter[key] = mark
			delete(s.refills, key)
			close(done)
			s.bgMu.Unlock()
		}()
		// Search as Play does (cour mapping, owner-chosen episode group), so
		// the answer is the one Play reads under the same key. The lookups
		// may load their data, so they run here, never on the caller's path.
		lookupCtx, cancelLookup := context.WithTimeout(s.bgCtx, searchRefillBudget)
		sreq := s.explicitNumberedRequest(lookupCtx, s.searchRequest(lookupCtx, title))
		cancelLookup()
		ls.retarget(sreq)
		// Recheck the cache: a foreground search may have filled it since
		// admission. No admin-console discovery/observation side effects.
		start := time.Now()
		var profile *core.WaitProfile
		if os.Getenv("ETHER_PERF_PHASES") == "1" {
			ctx, profile = core.WithWaitProfile(ctx)
		}
		ctx, coverage := core.WithSearchCoverage(ctx)
		var results []core.Release
		var cached bool
		results, cached, err = s.searchCached(ctx, sreq, !unattended && s.searchNeedsRefresh(ctx, title, sreq))
		if profile != nil {
			s.log.Info("indexer prefetch finished", "key", title.Key, "purpose", purpose,
				"duration", time.Since(start), "candidates", len(results), "cached", cached,
				"complete", err == nil && !coverage.Incomplete(), "request_id", profile.ID, "phases", profile.Snapshot())
		}
		if err == nil && len(results) == 0 && !coverage.Incomplete() && searchCacheKey(sreq) == key {
			mark.emptyFor = &sreq
		}
		if !unattended && err == nil && len(results) > 0 {
			s.warmReleaseTitlesForSearch(title, sreq, results)
		}
	}()
	return done
}

func (s *Service) speculativeBudgetPaused(ctx context.Context) bool {
	if !core.SpeculativeIndexerWork(ctx) {
		return false
	}
	purpose := core.IndexerPurpose(ctx)
	s.bgMu.Lock()
	until := s.speculativeBudgetUntil[purpose]
	s.bgMu.Unlock()
	return s.now().Before(until)
}

func (s *Service) noteSpeculativeBudgetExhausted(ctx context.Context) {
	if !core.SpeculativeIndexerWork(ctx) {
		return
	}
	purpose := core.IndexerPurpose(ctx)
	s.bgMu.Lock()
	if s.speculativeBudgetUntil == nil {
		s.speculativeBudgetUntil = make(map[string]time.Time)
	}
	s.speculativeBudgetUntil[purpose] = s.now().Add(refillRetryDelay)
	s.bgMu.Unlock()
}
