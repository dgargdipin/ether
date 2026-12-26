package experience

import (
	"context"
	"fmt"
	"math"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

func recursiveRootTitleQuery(q frontend.ItemQuery) bool {
	return q.MediaBrowserTypes && q.Recursive && q.Filter.Query == "" && q.CollectionKey == 0 &&
		q.Level == "" && q.Role == "" && len(q.UnservedTypes) == 0 &&
		len(q.Types) > 0 && indexedBrowseQuery(&Library{}, q)
}

// rootTitlePage handles explicit recursive Movie/Series requests. Their
// catalogue results share one key space, even across local, Arr and TMDB
// libraries. Plugin keys have their own namespace and are merged separately.
func (s *Service) rootTitlePage(ctx context.Context, v *core.User, q frontend.ItemQuery) (core.Page, bool, error) {
	if !recursiveRootTitleQuery(q) || s.d.BrowseTitleUnion == nil || s.d.PageExclusions == nil {
		return core.Page{}, false, nil
	}
	libs := []core.Library{}
	if s.d.PluginLibraries == nil {
		for _, lib := range s.libraries() {
			libs = append(libs, core.Library{ID: core.LibraryID(lib.ID), Source: core.LibraryBuiltin, MediaType: lib.Type})
		}
	} else {
		var err error
		libs, err = reqmemo.Do(ctx, "experience:pluginlibs", func() ([]core.Library, error) {
			return s.d.PluginLibraries.Libraries(ctx)
		})
		if err != nil {
			return core.Page{}, true, err
		}
	}

	var filters []core.Filter
	var plugins []core.Library
	var pluginRanks []core.TitleBrowseRank
	ranker, canRankPlugins := s.d.PluginLibraries.(interface {
		RootTitleBrowseRank(context.Context, core.Library, frontend.ItemQuery, libraryfilter.PluginTitlePolicy) (core.TitleBrowseRank, error)
	})
	_, window := paging.Bounds(math.MaxInt, q.Offset, q.Limit)
	exclusions := make(map[core.MediaType]LibraryPageExclusions, len(q.Types))
	availableInSQL := true
	for _, lib := range libs {
		if !v.AllowsLibrary(lib.ID) {
			continue
		}
		mt, _, ok := s.publishedLibrary(ctx, lib)
		if !ok {
			continue
		}
		if lib.IsPluginBacked() {
			if (q.IndexedOnly && (q.CatalogueOnly || q.Filter.Group != nil)) || wantsCataloguePerson(q.Filter) ||
				(q.Favorite != nil && *q.Favorite) || s.pluginTitlesHidden(v) {
				continue
			}
			plugins = append(plugins, lib)
			continue
		}
		if lib.Source == core.LibraryCollection && lib.CollectionID <= 0 {
			continue
		}
		for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
			if (mt != "" && mt != typ) || !slices.Contains(q.Types, typ) || slices.Contains(q.ExcludedTypes, typ) {
				continue
			}
			ex, ok := exclusions[typ]
			if !ok {
				ex = s.d.PageExclusions(ctx, v, typ)
				if ex.Err != nil {
					return core.Page{}, true, ex.Err
				}
				exclusions[typ] = ex
			}
			f := s.libraryBrowseFilter(ctx, v, lib, q.Filter)
			f.Type = typ
			// The union binds large key sets in one array and can carry
			// viewer blocks without falling back to per-library scans.
			keys, genres, keywords := ex.Keys, ex.ExcludeGenres, ex.ExcludeKeywords
			ex.Keys, ex.ExcludeGenres, ex.ExcludeKeywords = nil, nil, nil
			f, fits, none := viewerBrowseFilter(f, v, ex, typ)
			f.ExcludeKeys = append(f.ExcludeKeys, keys...)
			f.ExcludeGenres = append(slices.Clone(f.ExcludeGenres), genres...)
			f.ExcludeKeywords = append(slices.Clone(f.ExcludeKeywords), keywords...)
			if !fits {
				return core.Page{}, false, nil
			}
			if none {
				continue
			}
			f, fits, none, err := s.userStateFilter(ctx, v, f, q)
			if err != nil || !fits {
				return core.Page{}, false, err
			}
			if !none {
				filters = append(filters, f)
				availableInSQL = availableInSQL && ex.AvailabilityInSQL
			}
		}
	}
	var pluginWindow []core.Title
	pluginKeys := make(map[core.RatingKey]bool)
	basePolicy, complete := s.rootPluginTitlePolicy(ctx, v, q, exclusions)
	var fallbackPlugins, rankedPlugins []core.Library
	// Until an upgrade has projected every stored item, plugin libraries are
	// read item by item.
	projected := true
	if p, ok := s.d.PluginLibraries.(interface{ TitleProjectionReady(context.Context) bool }); ok && len(plugins) > 0 {
		projected = p.TitleProjectionReady(ctx)
	}
	for _, lib := range plugins {
		scoped := s.rootPluginLibraryQuery(ctx, lib, q)
		if !canRankPlugins || !projected {
			fallbackPlugins = append(fallbackPlugins, lib)
			continue
		}
		policy, sqlQ := basePolicy, scoped
		shape := scoped
		if f := shape.Filter.ReleasedFilters; len(f) == 1 && f[0].Op == ">=" {
			shape.Filter.ReleasedFilters = nil
		}
		if !complete || !pluginQuerySQLReady(shape) {
			var ready bool
			if !complete {
				sqlQ, ready = s.pluginBrowseQuery(ctx, v, lib, scoped)
			}
			if !ready {
				// An opaque host policy may still reject a rated title.
				// Prove an empty candidate domain from the mandatory cap
				// before invoking any per-item policy.
				if v.MaxContentRating != "" && pluginQuerySQLReady(shape) {
					scoped.Sort = core.SortKey
					rank, err := ranker.RootTitleBrowseRank(ctx, lib, scoped, libraryfilter.PluginTitlePolicy{RatingCap: v.MaxContentRating})
					if err != nil {
						return core.Page{}, true, err
					}
					if rank.SQL == "" {
						continue
					}
					probe, err := s.d.BrowseTitleUnion(ctx, core.BrowseQuery{Sort: core.SortKey, Limit: 1, NoTotal: true}, nil, rank)
					if err != nil {
						return core.Page{}, true, err
					}
					if len(probe.Items) == 0 {
						continue
					}
				}
				fallbackPlugins = append(fallbackPlugins, lib)
				continue
			}
		}
		sqlQ.Sort, sqlQ.Desc = q.Sort, q.Desc
		if !q.SuppressExpand {
			if exp, ok := s.d.PluginLibraries.(PluginSliceExpander); ok {
				exp.MaybeExpand(ctx, lib, scoped)
			}
		}
		rank, err := ranker.RootTitleBrowseRank(ctx, lib, sqlQ, policy)
		if err != nil {
			return core.Page{}, true, err
		}
		if rank.SQL != "" {
			pluginRanks = append(pluginRanks, rank)
			rankedPlugins = append(rankedPlugins, lib)
		}
	}

	if len(fallbackPlugins) > 0 {
		responseexpiry.RequireFallback(ctx)
		// A fallback scope may overlap an indexed collection of the same
		// kind. Use one cursor walk for each plugin scope in that request.
		pluginRanks = nil
		for _, lib := range append(rankedPlugins, fallbackPlugins...) {
			scoped := s.rootPluginLibraryQuery(ctx, lib, q)
			err := s.scanRootPluginTitlePages(ctx, v, lib, scoped, func(items []core.Title) error {
				var err error
				pluginWindow, err = s.extendRootTitleWindow(ctx, q, pluginWindow, items, pluginKeys, window)
				return err
			})
			if err != nil {
				return core.Page{}, true, err
			}
		}
	}
	bq := core.BrowseQuery{Sort: q.Sort, Desc: q.Desc, Offset: max(q.Offset, 0), Limit: q.Limit, NoTotal: q.NoTotal && !q.CountOnly && !q.CheapTotal}
	if q.Sort.IsLastViewed() {
		bq.SortLastViewed, bq.SortViewerID = true, v.ID
	}
	if len(pluginKeys) > 0 {
		bq.Offset, bq.Limit = 0, window
	}
	if q.CountOnly {
		bq.Offset, bq.Limit = 0, 0
	}
	page, nativeItems, err := s.loadRootTitlePage(ctx, bq, filters, pluginRanks)
	if err != nil {
		return core.Page{}, true, err
	}
	if !s.indexedPageHolds(ctx, v, nativeItems, q, availableInSQL) {
		availableInSQL = false
		ok, err := s.rootTitlePageHolds(ctx, v, q, nativeItems, filters, exclusions)
		if err != nil || !ok {
			responseexpiry.RequireFallback(ctx)
			return core.Page{}, ok, err
		}
	}
	if len(pluginKeys) > 0 {
		items, err := s.extendRootTitleWindow(ctx, q, pluginWindow, page.Items, nil, window)
		if err != nil {
			return core.Page{}, true, err
		}
		start, end := paging.Bounds(len(items), q.Offset, q.Limit)
		page.Items = items[start:end]
		if bq.NoTotal {
			page.Total = q.Offset + len(page.Items)
		} else {
			page.Total += len(pluginKeys)
		}
	}
	if availableInSQL && len(fallbackPlugins) == 0 {
		responseexpiry.ReportAvailabilityScope(ctx)
	}
	return page, true, nil
}

func (s *Service) rootPluginLibraryQuery(ctx context.Context, lib core.Library, q frontend.ItemQuery) frontend.ItemQuery {
	q.PluginTitleFilter, q.Filter = core.SplitPluginTitleFilter(q.Filter)
	return s.sanitizePluginLibraryQuery(ctx, lib, q)
}

func (s *Service) loadRootTitlePage(ctx context.Context, q core.BrowseQuery, filters []core.Filter, ranks []core.TitleBrowseRank) (core.Page, []core.Title, error) {
	for range 2 {
		page, err := s.d.BrowseTitleUnion(ctx, q, filters, ranks...)
		if err != nil {
			return core.Page{}, nil, err
		}
		if q.Limit <= 0 || q.Offset >= page.Total {
			return page, page.Items, nil
		}
		native := page.Items
		if len(ranks) > 0 {
			native = nil
			var keys []core.RatingKey
			for _, item := range page.Items {
				if item.Key.IsPluginKey() {
					keys = append(keys, item.Key)
				} else {
					native = append(native, item)
				}
			}
			if len(keys) > 0 {
				views, err := s.d.PluginLibraries.ItemsMany(core.WithNoContainerExpand(ctx), keys)
				if err != nil {
					return core.Page{}, nil, err
				}
				if len(views) != len(keys) {
					// A ranked key may have disappeared or changed policy.
					// Re-read the ordinal before responding with a hole.
					q.DirectTitleUnion = true
					continue
				}
				for i, item := range page.Items {
					if view, ok := views[item.Key]; ok {
						view.Title.LastViewedSortAt = item.LastViewedSortAt
						page.Items[i] = view.Title
					}
				}
			}
		}
		if !page.TotalExact || len(page.Items) == min(q.Limit, page.Total-q.Offset) {
			return page, native, nil
		}
		q.DirectTitleUnion = true
	}
	return core.Page{}, nil, fmt.Errorf("experience: incomplete root title page at offset %d", q.Offset)
}

func (s *Service) rootPluginTitlePolicy(ctx context.Context, v *core.User, q frontend.ItemQuery, exclusions map[core.MediaType]LibraryPageExclusions) (libraryfilter.PluginTitlePolicy, bool) {
	var policy libraryfilter.PluginTitlePolicy
	provider, known := s.d.Visibility.Policy.(interface {
		PluginTitleCataloguePolicy(*core.User) libraryfilter.PluginTitlePolicy
	})
	if known {
		policy = provider.PluginTitleCataloguePolicy(v)
	}
	if !known && s.d.Visibility.Policy != nil {
		return policy, false
	}
	typ := q.Types[0]
	ex, ok := exclusions[typ]
	if !ok {
		ex = s.d.PageExclusions(ctx, v, typ)
	}
	if ex.Err != nil {
		return policy, false
	}
	policy.RatingCap = v.MaxContentRating
	policy.BlockedGenres = ex.ExcludeGenres
	policy.HiddenKeys = ex.Keys
	policy.Movie, policy.Show = ex.Movie, ex.Television
	return policy, true
}

func (s *Service) rootTitlePageHolds(ctx context.Context, v *core.User, q frontend.ItemQuery, items []core.Title, filters []core.Filter, exclusions map[core.MediaType]LibraryPageExclusions) (bool, error) {
	// An owned title can pass a library's policy even when discovery hides
	// it globally. Validate it in a scope that actually admitted its key.
	if s.d.MatchTitleKeys == nil {
		return false, nil
	}
	pending := slices.Clone(items)
	for _, f := range filters {
		if len(pending) == 0 {
			break
		}
		keys := make([]core.RatingKey, 0, len(pending))
		for _, title := range pending {
			if f.IncludeKeys == nil || slices.Contains(f.IncludeKeys, title.Key) {
				keys = append(keys, title.Key)
			}
		}
		if len(keys) == 0 {
			continue
		}
		f.IncludeKeys = keys
		matched, err := s.d.MatchTitleKeys(ctx, f)
		if err != nil {
			return false, err
		}
		scoped := core.WithLibraryVisibilityScope(ctx, f)
		items := make([]core.Title, 0, len(matched))
		for _, title := range pending {
			if matched[title.Key] {
				items = append(items, title)
			}
		}
		if s.indexedPageHolds(scoped, v, items, q, exclusions[f.Type].AvailabilityInSQL) {
			pending = slices.DeleteFunc(pending, func(title core.Title) bool { return matched[title.Key] })
		}
	}
	return len(pending) == 0, nil
}

// scanRootPluginTitlePages is the compatibility path for plugin policies
// that still need projected facts. Advance a cursor once instead of restarting
// each batch at a numeric offset and recounting the library.
func (s *Service) scanRootPluginTitlePages(ctx context.Context, v *core.User, lib core.Library, q frontend.ItemQuery, add func([]core.Title) error) error {
	if (q.Favorite != nil && *q.Favorite) || s.pluginTitlesHidden(v) {
		return nil
	}
	if !q.SuppressExpand {
		if exp, ok := s.d.PluginLibraries.(PluginSliceExpander); ok {
			exp.MaybeExpand(ctx, lib, q)
		}
	}
	query, indexed := s.pluginBrowseQuery(ctx, v, lib, q)
	query.NoTotal, query.CheapTotal = true, false
	var cursor string
	for {
		page, err := s.d.PluginLibraries.Browse(ctx, lib, query, cursor, 500)
		if err != nil {
			return err
		}
		items := page.Items
		if !indexed {
			items, err = s.filterPluginTitles(ctx, v, items, q)
			if err != nil {
				return err
			}
		}
		if err := add(items); err != nil {
			return err
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			return nil
		}
		cursor = page.NextCursor
	}
}

// scanRootTitlePages is for separate key spaces and policies that cannot be
// represented in the catalogue union. No more than one batch and the requested
// output window need full title rows.
func scanRootTitlePages(q frontend.ItemQuery, read func(frontend.ItemQuery) (core.Page, error), add func([]core.Title) error) error {
	const batchSize = 500
	q.Offset, q.Limit, q.After = 0, batchSize, 0
	for {
		page, err := read(q)
		if err != nil {
			return err
		}
		if err := add(page.Items); err != nil {
			return err
		}
		q.Offset += len(page.Items)
		if len(page.Items) == 0 || (page.TotalExact && q.Offset >= page.Total) {
			return nil
		}
		q.SuppressExpand = true
	}
}

func (s *Service) extendRootTitleWindow(ctx context.Context, q frontend.ItemQuery, window, items []core.Title, seen map[core.RatingKey]bool, limit int) ([]core.Title, error) {
	for _, title := range items {
		if !seen[title.Key] {
			if seen != nil {
				seen[title.Key] = true
			}
			window = append(window, title)
		}
	}
	if q.Sort.IsLastViewed() || q.Sort == core.SortUpdated {
		SortBrowseTimes(window, q)
	} else if err := s.sortTitles(ctx, window, q); err != nil {
		return nil, err
	}
	if len(window) > limit {
		clear(window[limit:])
		window = window[:limit]
	}
	return window, nil
}
