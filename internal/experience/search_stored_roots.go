package experience

import (
	"context"
	"reflect"
	"slices"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

// All indexed clients use one page/count contract. An adapter needs to
// declare its indexed rank source and admission policy.
func (s *Service) searchStoredPage(ctx context.Context, v *core.User, query string, types []core.MediaType, scope core.Library, q frontend.ItemQuery, keywordOnly bool) (frontend.SearchPage, bool, error) {
	page, confident, handled, err := s.searchStoredRoots(ctx, v, query, types, scope, q, keywordOnly)
	if err == nil && !handled {
		err = core.ErrLibraryPageUnavailable
	}
	return page, confident, err
}

// storedSearch reports whether searches are answered from the stored index:
// it is configured and, after an upgrade, completely built.
func (s *Service) storedSearch(ctx context.Context) (bool, error) {
	if s.d.StoredRootSearchPage == nil {
		return false, nil
	}
	if s.d.StoredSearchReady == nil {
		return true, nil
	}
	return s.d.StoredSearchReady(ctx)
}

// Plex keeps its existing hub and descriptive-result presentation. Its
// title resolver uses the same admitted catalogue ranks as paged search.
func (s *Service) indexedResolvedTitles(ctx context.Context, v *core.User, query string, types []core.MediaType, limit int) ([]core.Title, error) {
	if v == nil {
		return nil, core.ErrNotFound
	}
	types = slices.DeleteFunc(slices.Clone(types), func(t core.MediaType) bool {
		return t != core.TypeMovie && t != core.TypeShow && t != core.TypeSeason && t != core.TypeEpisode
	})
	if len(types) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	view := frontend.SearchViewFrom(ctx)
	var scope core.Library
	var err error
	if view != "" {
		scope, _, err = s.browseLibraryScope(ctx, v, view)
		if err != nil {
			return nil, err
		}
		ctx = core.WithScopedSearch(ctx)
	}
	ctx = core.WithPublishedAvailability(core.WithExplicitSearch(ctx))
	page, _, err := s.searchStoredPage(ctx, v, query, types, scope, frontend.ItemQuery{
		Types: types, SearchView: view, Limit: limit, CatalogueOnly: true,
		// The renderer checks cached Plex ratings too. Apply that check
		// to stored hits before the page cut, including in global search.
		Filter: core.Filter{SaferPlexRating: v.MaxContentRating != "" && core.PlexSaferRating(ctx)},
	}, true)
	return page.Page.Items, err
}

func (s *Service) searchStoredRoots(ctx context.Context, v *core.User, query string, types []core.MediaType, scope core.Library, q frontend.ItemQuery, keywordOnly bool) (frontend.SearchPage, bool, bool, error) {
	perftrace.CatalogueBranchPhase(ctx, "source_policy")
	ctx, pending := core.WithSearchPending(ctx)
	if s.d.Protocol == "silo" && !core.IsShortSearch(query) {
		ctx = core.WithColdSearch(ctx)
	}
	order := core.SearchPageOrder{
		Sort: q.Sort, Desc: q.Desc, SeriesTitleSort: q.SeriesTitleSort, EpisodeTitleTieBreak: q.EpisodeTitleTieBreak,
		StartAt: q.StartAt, AdjacentTo: q.AdjacentTo,
	}
	order.MatchEpisodeParents = s.d.Protocol == "vela" && q.CatalogueOnly && slices.Equal(q.Types, []core.MediaType{core.TypeShow}) &&
		slices.Contains(types, core.TypeShow) && !catalog.IsExternalTitleSearch(query)
	pluginScope := scope.IsPluginBacked()
	switch {
	case pluginScope && order.Sort.IsLastViewed():
		order.Sort = core.SortLastViewed
	case order.Sort.IsLastViewed() || order.Sort == core.SortUpdated:
		// Global search retains relevance for these sorts.
		order.Sort, order.Desc = "", false
	}
	if pluginScope && scope.Source == core.LibraryCollection && (q.Sort == "" || q.Sort == core.SortTitle) {
		order.CollectionTitleOrder = true
		order.Sort = core.SortTitle
	}
	if s.d.PageExclusions == nil || s.d.Search.Natural != nil ||
		!order.Indexed() ||
		!storedSearchFilterSupported(q.Filter) {
		return frontend.SearchPage{}, false, false, nil
	}
	indexed, err := s.storedSearch(ctx)
	if err != nil || !indexed {
		return frontend.SearchPage{}, false, false, err
	}
	for _, typ := range types {
		if !pluginScope && typ != core.TypeMovie && typ != core.TypeShow && typ != core.TypeSeason && typ != core.TypeEpisode {
			return frontend.SearchPage{}, false, false, nil
		}
	}
	var libs []core.Library
	switch {
	case scope.ID != 0:
		libs = []core.Library{scope}
	case s.d.PluginLibraries != nil:
		var err error
		libs, err = s.d.PluginLibraries.Libraries(ctx)
		if err != nil {
			return frontend.SearchPage{}, false, false, err
		}
	default:
		for _, lib := range s.libraries() {
			libs = append(libs, core.Library{ID: core.LibraryID(lib.ID), MediaType: lib.Type, Source: core.LibraryBuiltin})
		}
	}
	var providerKeys []core.RatingKey
	if q.FilterByProviderIDs {
		keys, err := s.resolveProviderIDKeys(ctx, q.ProviderIDs, types)
		if err != nil {
			return frontend.SearchPage{}, false, false, err
		}
		providerKeys = append([]core.RatingKey{}, keys...)
	}
	var filters []core.Filter
	var pluginRanks []core.StoredPluginSearchRank
	var pluginLive []core.Title
	var seasons *core.IndexedSeasonFilter
	var seasonsLoaded bool
	exclusions := make(map[core.MediaType]LibraryPageExclusions, len(types))
	for _, lib := range libs {
		if !v.AllowsLibrary(lib.ID) {
			continue
		}
		media, _, published := s.publishedLibrary(ctx, lib)
		if !published {
			continue
		}
		if lib.IsPluginBacked() {
			if q.CatalogueOnly || q.FilterByProviderIDs || !pluginScope && catalog.IsExternalTitleSearch(query) || s.pluginTitlesHidden(v) || (!pluginScope && !s.PluginInGlobalSearch(ctx, lib.PluginID)) {
				continue
			}
			check, ok := s.d.PluginLibraries.(interface {
				SearchHasMatchingLevels(context.Context, core.Library, frontend.ItemQuery) (bool, error)
			})
			if !ok {
				return frontend.SearchPage{}, false, false, nil
			}
			matches, err := check.SearchHasMatchingLevels(ctx, lib, q)
			if err != nil {
				return frontend.SearchPage{}, false, false, err
			}
			if !matches {
				continue
			}
			source, ok := s.d.PluginLibraries.(interface {
				StoredPluginSearchRanks(context.Context, core.Library, string, frontend.ItemQuery, libraryfilter.PluginTitlePolicy) (core.StoredPluginSearchRank, []core.Title, bool, error)
			})
			if !ok {
				return frontend.SearchPage{}, false, false, nil
			}
			if q.Favorite != nil && *q.Favorite {
				continue
			}
			policyQuery := q
			policyQuery.Types = types
			if len(policyQuery.Types) == 0 {
				policyQuery.Types = []core.MediaType{core.TypeMovie}
			}
			policy, ok := s.rootPluginTitlePolicy(ctx, v, policyQuery, exclusions)
			if !ok {
				return frontend.SearchPage{}, false, true, core.ErrLibraryPageUnavailable
			}
			pluginQuery := q
			pluginQuery.Filter.Query = ""
			rank, live, supported, err := source.StoredPluginSearchRanks(core.WithCatalogViewer(ctx, v), lib, query, pluginQuery, policy)
			if err != nil || !supported {
				return frontend.SearchPage{}, false, false, err
			}
			if rank.SQL != "" {
				pluginRanks = append(pluginRanks, rank)
			}
			live, err = s.filterPluginTitles(ctx, v, live, pluginQuery)
			if err != nil {
				return frontend.SearchPage{}, false, false, err
			}
			pluginLive = append(pluginLive, live...)
			continue
		}
		if q.Level != "" || q.Role != "" {
			continue
		}
		if lib.RulesBroken {
			return frontend.SearchPage{}, false, false, nil
		}
		if lib.Source == core.LibraryCollection && lib.CollectionID <= 0 {
			continue
		}
		for _, typ := range types {
			if !searchScopeType(media, typ) || (q.Filter.Type != "" && typ != q.Filter.Type) {
				continue
			}
			ex, ok := exclusions[typ]
			if !ok {
				visibilityType := typ
				if typ == core.TypeEpisode || typ == core.TypeSeason {
					visibilityType = core.TypeShow
				}
				ex = s.d.PageExclusions(ctx, v, visibilityType)
				if ex.Err != nil {
					return frontend.SearchPage{}, false, false, ex.Err
				}
				exclusions[typ] = ex
			}
			if !ex.AvailabilityInSQL && (s.d.Visibility.FilterAvailable != nil || s.d.FilterAvailable != nil) {
				return frontend.SearchPage{}, false, true, core.ErrLibraryPageUnavailable
			}
			base := s.libraryBrowseFilter(ctx, v, lib, q.Filter)
			base.SaferPlexRating = base.SaferPlexRating || lib.FolderOnly() && core.PlexSaferRating(ctx)
			if core.IsBuiltinLibrary(lib.ID) && q.SearchView == "" {
				base.ExtraRules = nil
			}
			base.Type = typ
			if q.FilterByProviderIDs {
				base.IncludeKeys = providerKeys
			}
			if typ == core.TypeEpisode || typ == core.TypeSeason || typ == core.TypeShow && order.MatchEpisodeParents {
				if !seasonsLoaded {
					var fallback bool
					var err error
					if policy, ok := s.d.Visibility.Policy.(interface {
						IndexedSearchSeasonFilter(context.Context) (*core.IndexedSeasonFilter, bool, error)
					}); ok && (q.Season != nil || q.RegularEpisodesOnly || q.Sort == core.SortEpisodeSequence || q.Sort == core.SortIndex) {
						seasons, fallback, err = policy.IndexedSearchSeasonFilter(ctx)
					} else {
						seasons, fallback, err = s.d.Visibility.IndexedSeasonFilter(ctx)
					}
					if err != nil {
						return frontend.SearchPage{}, false, true, err
					}
					if fallback {
						return frontend.SearchPage{}, false, true, core.ErrLibraryPageUnavailable
					}
					if q.Season != nil || q.RegularEpisodesOnly {
						positions := core.IndexedSeasonFilter{ShowSpecials: true}
						if seasons != nil {
							positions = *seasons
						}
						positions.SearchNumber = q.Season
						positions.RegularOnly = q.RegularEpisodesOnly
						seasons = &positions
					}
					order.EpisodeOrder = seasons
					seasonsLoaded = true
				}
				base.IndexedSeasons = seasons
			} else if q.Season != nil && *q.Season != 0 {
				continue
			}
			filter, none := applyViewerBrowseFilter(base, v, ex, typ)
			if none {
				continue
			}
			filter = withWatched(filter, v, q.Watched)
			if q.Favorite != nil || q.Resumable {
				group := core.FilterGroup{UserID: v.ID, Favorite: q.Favorite}
				if q.Resumable {
					group.InProgress = boolPtr(true)
				}
				if filter.Group == nil {
					filter.Group = &group
				} else {
					filter.Group = &core.FilterGroup{Operator: "and", Children: []core.FilterGroup{*filter.Group, group}}
				}
			}
			filters = append(filters, filter)
		}
	}
	if len(filters) == 0 && len(pluginRanks) == 0 && len(pluginLive) == 0 {
		if err := ctx.Err(); err != nil {
			return frontend.SearchPage{}, false, true, err
		}
		if q.StartAt != 0 || q.AdjacentTo != 0 {
			return frontend.SearchPage{}, false, true, core.ErrNotFound
		}
		result := canonicalSearchWindowPage(core.CanonicalSearchPage{}, q, pending.Pending())
		result.TotalExact, result.Page.TotalExact = !result.Pending, !result.Pending
		return result, false, true, nil
	}

	limit := q.Limit
	if q.CountOnly {
		limit = 0
	}
	ctx = s.d.Search.withViewer(ctx, v)
	authorizeLive := func(ctx context.Context, hits []core.Title) ([]core.Title, error) {
		allowed, err := s.visibleCandidates(ctx, v, hits)
		if err != nil {
			return nil, err
		}
		if q.SearchView != "" {
			allowed, err = s.searchScopeItems(ctx, v, scope, allowed)
			if err != nil {
				return nil, err
			}
		}
		if q.FilterByProviderIDs {
			allowed = slices.DeleteFunc(slices.Clone(allowed), func(t core.Title) bool {
				return !slices.Contains(providerKeys, t.Key) && !titleMatchesProviderIDs(t, q.ProviderIDs)
			})
		}
		return s.filterTitleCandidates(ctx, v, allowed, q)
	}
	var leading core.SearchLeadingResults
	if !keywordOnly && s.d.Protocol != "vela" && !pluginScope && !catalog.IsStoredTitleIDSearch(query) && !catalog.IsPersonIDSearch(query) {
		leading = s.searchLeadingResults(v, query, types, q, scope, authorizeLive)
	}
	perftrace.CatalogueBranchPhase(ctx, "catalogue")
	page, ok, err := s.d.StoredRootSearchPage(ctx, query, types, filters, order, max(0, q.Offset), limit, pluginRanks, pluginLive, leading, authorizeLive)
	if err != nil || !ok {
		return frontend.SearchPage{}, false, false, err
	}

	perftrace.CatalogueBranchPhase(ctx, "plugin_details")
	if err := s.hydrateStoredPluginSearchPage(ctx, &page, libs, q); err != nil {
		return frontend.SearchPage{}, false, true, err
	}
	if err := ctx.Err(); err != nil {
		return frontend.SearchPage{}, false, true, err
	}

	result := canonicalSearchWindowPage(page, q, pending.Pending())
	result.TotalExact, result.Page.TotalExact = !result.Pending, !result.Pending
	return result, page.Named, true, nil
}

func (s *Service) hydrateStoredPluginSearchPage(ctx context.Context, page *core.CanonicalSearchPage, libs []core.Library, q frontend.ItemQuery) error {
	var pluginKeys []core.RatingKey
	collections := make(map[core.LibraryID][]core.RatingKey)
	for _, row := range page.Items {
		if row.Key.IsPluginKey() && row.Title == "" {
			if row.LibraryID != 0 {
				collections[row.LibraryID] = append(collections[row.LibraryID], row.Key)
			} else {
				pluginKeys = append(pluginKeys, row.Key)
			}
		}
	}
	if len(pluginKeys) == 0 && len(collections) == 0 {
		return nil
	}
	hydrate := core.WithNoContainerExpand(ctx)
	var views map[core.RatingKey]PluginItemView
	var err error
	if len(pluginKeys) > 0 {
		if source, ok := s.d.PluginLibraries.(interface {
			StoredSearchTitles(context.Context, frontend.ItemQuery, []core.RatingKey) (map[core.RatingKey]PluginItemView, error)
		}); ok {
			views, err = source.StoredSearchTitles(hydrate, q, pluginKeys)
		} else {
			views, err = s.d.PluginLibraries.ItemsMany(core.WithPluginDiscovery(hydrate), pluginKeys)
		}
		if err != nil {
			return err
		}
	}
	collectionViews := make(map[core.LibraryID]map[core.RatingKey]PluginItemView, len(collections))
	if len(collections) > 0 {
		source, ok := s.d.PluginLibraries.(interface {
			StoredSearchCollectionTitles(context.Context, core.Library, frontend.ItemQuery, []core.RatingKey) (map[core.RatingKey]PluginItemView, error)
		})
		if !ok {
			return core.ErrLibraryPageUnavailable
		}
		for _, lib := range libs {
			keys := collections[lib.ID]
			if len(keys) == 0 {
				continue
			}
			collectionViews[lib.ID], err = source.StoredSearchCollectionTitles(hydrate, lib, q, keys)
			if err != nil {
				return err
			}
		}
	}
	items := page.Items[:0]
	for _, row := range page.Items {
		if row.Key.IsPluginKey() && row.Title == "" {
			source := views
			if row.LibraryID != 0 {
				source = collectionViews[row.LibraryID]
			}
			view, ok := source[row.Key]
			if !ok {
				continue
			}
			view.Title.SearchScore = row.SearchScore
			row = view.Title
		}
		items = append(items, row)
	}
	page.Items = items
	return nil
}

// searchLeadingResults retains the ready description's order ahead of
// keyword hits. It runs after the catalogue has found query-wide title
// evidence and applies the same request policy to the contribution.
func (s *Service) searchLeadingResults(v *core.User, query string, types []core.MediaType, q frontend.ItemQuery, scope core.Library,
	authorize func(context.Context, []core.Title) ([]core.Title, error),
) core.SearchLeadingResults {
	if len(types) == 0 || s.d.Search.Vibe.Source == nil {
		return nil
	}
	return func(ctx context.Context, named bool, total int) ([]core.Title, error) {
		search := s.d.Search
		if ds, ok := search.Vibe.Source.(core.DescriptiveSearcher); ok {
			search.gate = s.ensureSearchGate()
			if named || !IsDescriptiveQuery(query, nil, ds.DescriptiveSearchAvailable()) {
				search.gate.supersede(ctx, v, query)
				return nil, nil
			}
			_, raw, handled, err := search.resolveDescriptive(ctx, v, query, types, false, false)
			if err != nil {
				if ctx.Err() != nil {
					return nil, nil
				}
				return nil, err
			}
			if !handled || len(raw) == 0 {
				return nil, nil
			}
			items, err := authorize(ctx, raw)
			if err != nil {
				return nil, err
			}
			items = s.GlobalSearchTitles(ctx, items)
			return items, s.sortTitles(ctx, items, q)
		}
		if total != 0 || core.IsShortSearch(query) {
			return nil, nil
		}
		items, err := s.vibeMembers(ctx, v, query, q)
		if err != nil {
			return nil, err
		}
		if q.SearchView != "" {
			items = slices.DeleteFunc(items, func(t core.Title) bool { return !searchScopeType(filterMediaType(scope), t.Type) })
			items, err = s.searchScopeItems(ctx, v, scope, items)
			if err != nil {
				return nil, err
			}
		}
		if err := s.sortTitles(ctx, items, q); err != nil {
			return nil, err
		}
		catalog.RankTitleNames(query, items)
		return items, nil
	}
}

// Only fields whose browse predicates match search's request semantics
// belong here. Any additional field goes through the general query path.
func storedSearchFilterSupported(f core.Filter) bool {
	sql := core.Filter{
		Type: f.Type, YearFrom: f.YearFrom, YearTo: f.YearTo,
		Years: f.Years, ExcludeYears: f.ExcludeYears,
		MinRating: f.MinRating, MaxRating: f.MaxRating, ExcludeRatings: f.ExcludeRatings,
		MinRuntime: f.MinRuntime, MaxRuntime: f.MaxRuntime, ExcludeRuntimes: f.ExcludeRuntimes,
		Genres: f.Genres, ExcludeGenres: f.ExcludeGenres, Languages: f.Languages,
		Countries: f.Countries, ExcludeCountries: f.ExcludeCountries,
		Studio: f.Studio, Studios: f.Studios, StudioFilters: f.StudioFilters,
		ContentRatings: f.ContentRatings, ExcludeContentRatings: f.ExcludeContentRatings,
		MinContentRating: f.MinContentRating, MaxContentRating: f.MaxContentRating,
		ReleasedFilters: f.ReleasedFilters, ExcludeKeys: f.ExcludeKeys,
		Collection: f.Collection, Collections: f.Collections, ExcludeCollections: f.ExcludeCollections,
		Person: f.Person, Credits: f.Credits, Query: f.Query, TitleFilters: f.TitleFilters,
		Group: f.Group, Facets: f.Facets, TabRules: f.TabRules, TabFallback: f.TabFallback,
		Tags: f.Tags, TagNames: f.TagNames, SaferPlexRating: f.SaferPlexRating, FirstCharacter: f.FirstCharacter, NameStartsWith: f.NameStartsWith,
		NameStartsWithOrGreater: f.NameStartsWithOrGreater, NameLessThan: f.NameLessThan,
	}
	return reflect.DeepEqual(f, sql)
}
