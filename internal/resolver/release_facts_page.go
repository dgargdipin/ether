package resolver

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// releaseFactsPageMemoKey names the request's per-release ranking facts. A
// ranking pass reads hard-subtitle verdicts and verification stamps for its
// candidates in one batch. A page of cards runs one pass per card, so the
// request keeps every row those batches read, misses included, and later
// passes take them from here instead of reading the same rows again.
const releaseFactsPageMemoKey = "resolver:release-facts-page"

// releaseFactsPage is consulted after the service's own caches, which hold
// anything recorded during the request, and before the database.
type releaseFactsPage struct {
	mu        sync.Mutex
	subtitles map[string]subtitlePageFact
	// verified is valid for one verification epoch; a revocation starts a
	// new epoch and the stamps are read again.
	epoch    uint64
	verified map[string]verifiedPageFact
}

type subtitlePageFact struct {
	burned, known bool
}

type verifiedPageFact struct {
	at    time.Time
	scope *verificationGeneration
}

func requestReleaseFactsPage(ctx context.Context) *releaseFactsPage {
	if !reqmemo.Active(ctx) {
		return nil
	}
	page, _ := reqmemo.Do(ctx, releaseFactsPageMemoKey, func() (*releaseFactsPage, error) {
		return &releaseFactsPage{}, nil
	})
	return page
}

// subtitlesRead moves the IDs this request already read out of missing.
func (p *releaseFactsPage) subtitlesRead(missing []string, out map[string]bool) []string {
	if p == nil || len(missing) == 0 {
		return missing
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	unread := missing[:0:0]
	for _, id := range missing {
		fact, read := p.subtitles[id]
		switch {
		case !read:
			unread = append(unread, id)
		case fact.known:
			out[id] = fact.burned
		}
	}
	return unread
}

func (p *releaseFactsPage) recordSubtitles(batch []string, found map[string]bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.subtitles == nil {
		p.subtitles = make(map[string]subtitlePageFact, len(batch))
	}
	for _, id := range batch {
		burned, known := found[id]
		p.subtitles[id] = subtitlePageFact{burned: burned, known: known}
	}
}

// verifiedRead moves the keys this request already read at this epoch out
// of missing, keeping the stamps the caller's window still trusts.
func (p *releaseFactsPage) verifiedRead(missing []string, epoch uint64, now time.Time, window time.Duration, out map[string]time.Time, hits map[string]*verificationGeneration) []string {
	if p == nil || len(missing) == 0 {
		return missing
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.epoch != epoch {
		return missing
	}
	unread := missing[:0:0]
	for _, id := range missing {
		fact, read := p.verified[id]
		if !read {
			unread = append(unread, id)
			continue
		}
		if classifyVerification(now, fact.at, window) == verificationFresh {
			out[id] = fact.at
			hits[id] = fact.scope
		}
	}
	return unread
}

func (p *releaseFactsPage) recordVerified(epoch uint64, id string, at time.Time, scope *verificationGeneration) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if epoch < p.epoch {
		return
	}
	if p.epoch != epoch || p.verified == nil {
		p.epoch, p.verified = epoch, make(map[string]verifiedPageFact)
	}
	p.verified[id] = verifiedPageFact{at: at, scope: scope}
}

// WithVersionPage reads, once for a page of cards, the per-release facts
// that each card's version ranking reads: verification stamps, hard-subtitle
// verdicts and probe facts. List renders rank a card's native local files
// and its cached streaming releases (withMoreVersions); without this every
// card read the same three tables for its own releases.
//
// It reads only the request's cached state: the local-file page already on
// ctx and the in-memory search cache. Releases it cannot see are read by the
// card's own pass as before.
func (s *Service) WithVersionPage(ctx context.Context, viewer *core.User, titles []core.Title) context.Context {
	if s == nil || len(titles) == 0 || s.resolverCfg().OneVersionPerResolution || ctx.Err() != nil {
		return ctx
	}
	var pool []core.Release
	for i := range titles {
		title := &titles[i]
		if kind := title.Key.Kind(); kind != core.KindMovie && kind != core.KindEpisode {
			continue
		}
		if title.ManualType != "" && title.ManualSearch == "" {
			continue
		}
		search := s.cachedSearchRequest(title)
		var releases []core.Release
		releases = append(releases, s.nativeLocalFilesFor(ctx, core.ResolveRequest{Title: title, User: viewer})...)
		if results, ok := s.peekSearchCache(searchCacheKey(search)); ok {
			releases = append(releases, streamingVersionReleases(results)...)
		}
		for _, rel := range releases {
			// The pass ranks each release targeted at the title, and probes
			// both forms.
			pool = append(pool, rel, withTarget(rel, search))
		}
	}
	return s.withReleaseFactsPage(ctx, pool)
}

// withReleaseFactsPage reads the three per-release facts for pool in one
// batch each and keeps them for the rest of the request.
func (s *Service) withReleaseFactsPage(ctx context.Context, pool []core.Release) context.Context {
	if len(pool) == 0 {
		return ctx
	}
	var keys, ids []string
	for _, rel := range pool {
		keys = append(keys, s.allVerificationKeys(rel)...)
		if rel.ID != "" {
			ids = append(ids, rel.ID)
		}
	}
	if s.healthTTL > 0 {
		s.verifiedAmongAt(ctx, keys, s.now(), s.healthTTL)
	}
	if s.resolverCfg().HardSubtitles != "allow" {
		s.subtitleVerdicts(ctx, ids)
	}
	return s.withProbePage(ctx, pool)
}
