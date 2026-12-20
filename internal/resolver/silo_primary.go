package resolver

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

const (
	siloPrimaryBudget       = 3500 * time.Millisecond
	siloPrimarySearchBudget = 1500 * time.Millisecond
)

// resolveSiloPrimary is a bounded first attempt ahead of full Auto discovery.
// A miss leaves the fleet cache, availability, and fallback decision to Resolve.
func (s *Service) resolveSiloPrimary(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, trace *Trace) *core.Resolution {
	indexer := s.siloPrimaryIndexer
	if indexer == "" || req.Client.Protocol != "silo" || req.User == nil || !req.User.IsOwner ||
		!playbackSearch(ctx) || core.IsSpeculative(ctx) || req.Client.Download ||
		(req.Title.Type != core.TypeMovie && req.Title.Type != core.TypeEpisode) {
		return nil
	}
	var skip string
	previous, final := core.ValidationPass(ctx)
	switch {
	case req.PreferredOnly || !core.IsAutoVersionSelector(req.Prefer) || req.PlayedRelease != "":
		skip = "selected_version"
	case !s.cachedOnly() || search.AttachedKey != 0 || core.DiscNavigation(ctx) || usesPluginRanking(profile) ||
		s.resolverCfg().SourcePreference == PreferUsenet:
		skip = "source_policy"
	case s.siloPrimaryLookup == nil || s.health == nil:
		skip = "lookup_unavailable"
	case previous != nil || final:
		skip = "validation_retry"
	default:
		if existing, _ := s.peekSearchCacheFor(search); len(existing) > 0 {
			skip = "full_search_ready"
		}
	}
	if skip != "" {
		s.log.Info("silo primary indexer skipped", "item", req.Title.Key, "indexer", indexer, "reason", skip)
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, siloPrimaryBudget)
	defer cancel()
	started := time.Now()
	outcome := "search_failed"
	var candidates, attempted int
	var discovery, validation time.Duration
	defer func() {
		s.log.Info("silo primary indexer finished", "item", req.Title.Key, "indexer", indexer, "outcome", outcome,
			"candidates", candidates, "attempted", attempted, "discovery", discovery, "validation", validation, "elapsed", time.Since(started))
	}()
	// Use the indexer's cache and keep a filtered timeout out of fallback coverage.
	queryCtx, cancelQuery := context.WithTimeout(ctx, siloPrimarySearchBudget)
	isolated, _ := core.WithSearchCoverage(context.Background())
	isolated, _, _ = core.WithSearchGather(isolated)
	queryCtx = core.CarrySearchGather(core.CarrySearchCoverage(queryCtx, isolated), isolated)
	finishDiscovery := core.MeasureWait(queryCtx, "resolver.primary_indexer.discovery")
	result, err := s.siloPrimaryLookup.SearchWithOptions(queryCtx, search, core.IndexerSearchOptions{
		OnlyIndexers: []string{indexer},
	})
	queryErr := queryCtx.Err()
	cancelQuery()
	finishDiscovery()
	discovery = time.Since(started)
	if queryErr != nil {
		outcome = primaryIndexerContextOutcome(queryErr)
		return nil
	}
	if err != nil {
		return nil
	}
	releases := slices.DeleteFunc(s.normalizeSearchResults(search, result.Releases), func(r core.Release) bool {
		return !strings.EqualFold(r.IndexerID, indexer) || r.Protocol != core.ProtocolTorrent || r.InfoHash == "" || r.OpensOnDemand()
	})
	candidates = len(releases)
	local := Trace{}
	ranked, _, err := s.rankCandidatesLocal(core.WithLocalResponse(ctx), req, search, profile, releases, &local, "", false)
	if err != nil {
		outcome = "ranking_failed"
		return nil
	}
	preferOriginal := titleOriginalLanguage(req.Title) != "" && releasepolicy.PrefersOriginalAudio(profile, req.User)
	preferred := wantedAudio(profile, req.User, "")
	// Allow any source tier the profile accepts at the target resolution.
	// A profile may prefer remux while also allowing a same-height WEB copy.
	cutoff := profile
	cutoff.QualityOrder = nil
	for _, height := range []int{req.Client.MaxHeight, req.Client.PreferredSourceHeight} {
		if height > 0 && (cutoff.MaxHeight == 0 || height < cutoff.MaxHeight) {
			cutoff.MaxHeight = height
		}
	}
	preferSubtitles := profile.CustomFormatScores[core.FormatViewerSubtitles] > 0 && len(wantedSubtitles(req.User)) > 0
	ranked = slices.DeleteFunc(ranked, func(c candidate) bool {
		if !reachesVaultCutoff(c, cutoff) || c.identityConflict || c.starved || c.videoPenalty != 0 || c.audio == audioConverts ||
			(preferSubtitles && !c.hasViewerSubtitles) {
			return true
		}
		if preferOriginal {
			return c.trackPreference < confirmedOriginalPreference
		}
		return profileRequiredLanguage(profile) == "" && len(preferred) > 0 && c.trackPreference == 0 &&
			!releasepolicy.DeclaresConcreteLanguage(c.rel.Info, preferred[0], req.Title)
	})
	if len(ranked) == 0 {
		outcome = "no_qualifying_release"
		return nil
	}
	// Keep grouped siblings and inconclusive checks out of the short attempt.
	// The full search can rank and validate them with its ordinary budget.
	for i := range ranked {
		ranked[i].fallbacks = nil
	}
	ctx = context.WithValue(ctx, unverifiedPoolKey{}, (*unverifiedPool)(nil))
	validationStarted := time.Now()
	finishValidation := core.MeasureWait(ctx, "resolver.primary_indexer.validation")
	idx, payload, err := s.validateCandidates(ctx, ranked[:min(len(ranked), 2)], &local, 1)
	finishValidation()
	validation = time.Since(validationStarted)
	for _, candidate := range local.Candidates {
		if candidate.Attempted {
			attempted++
		}
	}
	if ctx.Err() != nil {
		outcome = primaryIndexerContextOutcome(ctx.Err())
		return nil
	}
	if err != nil || idx < 0 {
		outcome = "validation_failed"
		return nil
	}
	link, err := debrid.DecodePayload(payload)
	if err != nil || link.Kind != config.DebridTorBox || link.URL == "" || link.Zip != nil {
		outcome = "no_direct_torbox_file"
		return nil
	}
	outcome = "used"
	s.rememberReleases(req.Title, releases)
	trace.Discovery = append(trace.Discovery, DiscoveryTrace{Path: "primary-indexer", Count: candidates})
	trace.SearchDuration = discovery
	trace.Candidates = local.Candidates
	return s.acceptResolution(ctx, req.Title.Key, ranked[idx:idx+1], 0, payload, trace)
}

func primaryIndexerContextOutcome(err error) string {
	if err == context.DeadlineExceeded {
		return "timeout"
	}
	return "cancelled"
}
