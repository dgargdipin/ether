package resolver

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// TitlePageCopies ranks display candidates without running playback validation.
// Live search publishes through the same search cache as Play.
func (s *Service) TitlePageCopies(ctx context.Context, req core.ResolveRequest, searchAll bool) []core.ReleaseVariant {
	title := req.Title
	if title == nil || !title.IsReleased(s.now()) {
		return nil
	}
	ctx = core.WithCatalogViewer(ctx, req.User)
	if !searchAll {
		ctx = core.WithUnattendedSearch(core.WithIndexerPurpose(ctx, core.IndexerPurposeWarmup))
	}
	dec := decideProfile(s.qualityCfg(), req.Client, req.User, titleTarget(title, s.membershipFor(ctx, title)))
	req.Client = dec.caps
	wanted := wantedAudio(dec.profile, req.User, s.catalogLanguage())
	var search core.SearchRequest
	var rows []core.Release
	if searchAll {
		ctx = core.WithCompleteDetailSearch(core.WithIndexerPurpose(ctx, core.IndexerPurposeDetail))
		search = s.searchRequest(ctx, title)
		search.UsenetOnly = usenetOnlyConfigured(s.resolverCfg())
		rows = s.searchTitlePage(withSeasonSplit(ctx, wanted, title), &search)
		if ctx.Err() != nil {
			return nil
		}
	} else {
		search = s.cachedSearchRequest(title)
		rows, _, _ = s.searchCached(ctx, search, false)
		rows = s.withVaultVersionSources(ctx, title, rows)
	}
	for _, r := range s.savedVersionSources(ctx, req) {
		rows = withRelease(rows, r)
	}
	pinID := ""
	if pin, ok := s.PinFor(title.Key); ok {
		rows = withRelease(rows, pin.Release)
		pinID = pin.Release.ID
	}
	choice := s.viewerTitleChoiceForResolve(ctx, req, nil)
	if choice != nil {
		rows = withRelease(rows, choice.Release)
	}
	rows = s.menuLocalFiles(ctx, req, rows)
	ranked, _, err := s.rankCandidatesLocal(forVersionMenu(ctx), req, search, dec.profile, rows, nil, pinID, true)
	if err != nil || ctx.Err() != nil {
		return nil
	}
	ranked = s.autoVersionCandidates(req.Client, dec.profile, clearIdentityVariants(ranked))
	ranked = s.routeSources(ranked, title, &Trace{})
	if len(ranked) == 0 {
		return nil
	}
	auto, _ := s.slotAutoWithSource(ctx, req, ranked, choice, s.viewerShowChoiceForResolve(req))
	if auto.ID == "" {
		return nil
	}
	// Check the selected copy's known hash without fetching a descriptor.
	if !searchAll && auto.Protocol == core.ProtocolTorrent && auto.InfoHash != "" {
		if preparer, ok := s.indexer.(sourcePreparer); ok {
			preparer.PrepareSources(ctx, []core.Release{auto})
		}
	}
	return []core.ReleaseVariant{{Auto: true, Release: auto, Info: s.EstimateReleaseMedia(title, auto, wanted)}}
}

// Recent complete page answers can serve Play without repeating the episode
// numbering and split-season queries.
const titlePageSearchReuse = 2 * time.Minute

func (s *Service) titlePageSearchAnswer(req core.SearchRequest) (searchCacheEntry, bool) {
	entry, ok := s.searchEntryFor(req)
	return entry, ok && entry.titlePage && s.now().Before(entry.refreshed.Add(titlePageSearchReuse))
}

func (s *Service) searchTitlePage(ctx context.Context, req *core.SearchRequest) []core.Release {
	// Only Play may reconsider a failed playback verdict.
	if _, unavailable := s.lastUnavailableChecked(ctx, int64(req.ItemKey)); unavailable {
		return nil
	}
	*req = s.explicitNumberedRequest(ctx, *req)
	if entry, ok := s.searchEntryFor(*req); ok && entry.completeForVersionSlots() {
		*req = withSearchEnrichment(*req, entry.req)
		return slices.Clone(entry.results)
	}

	ctx, coverage := core.WithSearchCoverage(ctx)
	ctx, gather, _ := core.WithSearchGather(ctx)
	s.mu.RLock()
	old, hadOld := s.searchCache[searchCacheKey(*req)]
	s.mu.RUnlock()
	// An expired answer must not be revived out of an indexer's own cache.
	fresh := hadOld && !s.now().Before(old.expires)
	results, cached, err := s.searchWithNumbering(ctx, req, fresh)
	if err != nil || ctx.Err() != nil {
		return nil
	}
	s.finishSearch(ctx, *req, results, gather)
	incomplete, gap := s.searchCoverage(coverage, results)
	if !cached && !incomplete && !gather.Incomplete() {
		// Extend the candidate list of the answer this lookup fetched.
		// Keep its original timestamps, and leave a concurrent writer's
		// answer alone.
		key := searchCacheKey(*req)
		s.mu.Lock()
		entry := s.searchCache[key]
		if ctx.Err() == nil && entry.pageGather == gather && !entry.forgotten && s.now().Before(entry.expires) {
			entry.req = *req
			entry.results = slices.Clone(s.stripNativeLocalFiles(results))
			entry.private = unionHashes(entry.private, gather.PrivateHashes())
			if !gap.IsZero() && gap.Before(entry.expires) {
				entry.expires, entry.gapUntil = gap, gap
			}
			entry.titlePage = true
			entry.pageGather = nil
			s.searchCache[key] = entry
		}
		s.mu.Unlock()
	}
	return results
}
