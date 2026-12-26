package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// favoriteRecursivePage answers a recursive TV listing filtered to the
// viewer's favorites ("IsFavorite", as Jellyfin for Roku's Favorites row asks,
// and as Moonfin's Favorites screen asks one type at a time, #405) from the
// favorites themselves. The library walk would otherwise expand every show into
// its seasons and episodes to find the handful the viewer starred, which reads
// every season of the library inside one request (#421). The set is the same: a
// favorite show, season or episode in this library that the viewer may see and
// that matches the query. Parent, when provided, is the series already loaded
// for a ParentId listing, which only returns that show's favorite episodes
// without expanding the series. ok is false when this path does not apply and
// the caller must list the library.
func (s *Service) favoriteRecursivePage(ctx context.Context, v *core.User, library *Library, parent *core.Title, q frontend.ItemQuery) (core.Page, bool, error) {
	if library == nil || library.Type != core.TypeShow || !q.Recursive || q.Favorite == nil || !*q.Favorite ||
		q.AdjacentTo != 0 || q.StartAt != 0 || q.Filter.IncludeKeys != nil || s.d.FavoriteTitleKeys == nil || s.d.CachedGetMany == nil {
		return core.Page{}, false, nil
	}
	keys, all, err := s.d.FavoriteTitleKeys(ctx, v, maxIndexedExclusions)
	if err != nil || !all {
		return core.Page{}, false, err
	}
	var showKey core.RatingKey
	readParents := s.d.ParentTitles
	if parent != nil {
		showKey = parent.Key
		// The single-series candidates all belong to the show already loaded
		// by Children. Reuse it for inherited policy and library admission.
		readParents = func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			return map[core.RatingKey]core.Title{showKey: *parent}, nil
		}
	} else if readParents == nil {
		readParents = s.d.CachedGetMany
	}
	want := func(typ core.MediaType) bool { return len(q.Types) == 0 || containsMediaType(q.Types, typ) }
	var tree []core.RatingKey
	for _, k := range keys {
		switch k.Kind() {
		case core.KindShow:
			// A single-series listing never returns the show or its seasons.
			if showKey == 0 && want(core.TypeShow) {
				tree = append(tree, k)
			}
		case core.KindSeason:
			if showKey == 0 && want(core.TypeSeason) {
				tree = append(tree, k)
			}
		case core.KindEpisode:
			if want(core.TypeEpisode) && (showKey == 0 || k.Allocated() || k.Parent().Parent() == showKey) {
				tree = append(tree, k)
			}
		}
	}
	permitted := []core.Title{}
	if len(tree) > 0 {
		titles, err := s.d.CachedGetMany(ctx, tree)
		if err != nil {
			return core.Page{}, false, err
		}
		var admittedShows map[core.RatingKey]bool
		if showKey == 0 && filterHasLibraryScope(q.Filter) {
			if s.d.Browse == nil {
				return core.Page{}, false, nil
			}
			var uniqueShows []core.RatingKey
			seenShow := map[core.RatingKey]bool{}
			for _, k := range tree {
				sk := seriesOfTitle(titles[k])
				if sk != 0 && !seenShow[sk] {
					seenShow[sk] = true
					uniqueShows = append(uniqueShows, sk)
				}
			}
			admittedShows = make(map[core.RatingKey]bool, len(uniqueShows))
			sf := scopedShowFilter(q.Filter, v)
			sf.CatalogViewerID = v.ID
			if len(uniqueShows) > 0 {
				sf.IncludeKeys = uniqueShows
				if s.d.MatchTitleKeys != nil {
					admittedShows, err = s.d.MatchTitleKeys(ctx, sf)
				} else {
					var page core.Page
					page, err = s.d.Browse(ctx, core.BrowseQuery{Filter: sf, Limit: len(uniqueShows), NoTotal: true})
					for _, title := range page.Items {
						admittedShows[title.Key] = true
					}
				}
				if err != nil {
					return core.Page{}, false, err
				}
			}
		}
		query := q
		query.Favorite = nil
		if query.Filter.Type == library.Type {
			query.Filter.Type = ""
		}
		var candidates []core.Title
		for _, k := range tree {
			title, found := titles[k]
			if !found {
				continue
			}
			sk := seriesOfTitle(title)
			if (showKey != 0 && sk != showKey) || (admittedShows != nil && !admittedShows[sk]) {
				continue
			}
			candidates = append(candidates, title)
		}
		if library.Virtual {
			vis := withoutSectionCheck(s.d.Visibility)
			var parentKeys []core.RatingKey
			seenParents := map[core.RatingKey]bool{}
			for _, title := range candidates {
				if title.ShowKey != 0 && !seenParents[title.ShowKey] {
					seenParents[title.ShowKey] = true
					parentKeys = append(parentKeys, title.ShowKey)
				}
			}
			if len(parentKeys) > 0 {
				parents, err := readParents(ctx, parentKeys)
				if err != nil {
					return core.Page{}, false, err
				}
				vis.GetTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
					if title, ok := parents[key]; ok && title.Key == key {
						return &title, nil
					}
					return nil, core.ErrNotFound
				}
			}
			candidates = vis.VisibleTitles(ctx, v, candidates)
		} else {
			candidates, err = s.allowTitlesWithParents(s.preparePageVisibility(ctx, v, candidates), v, candidates, readParents)
			if err != nil {
				return core.Page{}, false, err
			}
		}
		permitted, err = s.filterTitleCandidates(ctx, v, candidates, query)
		if err != nil {
			return core.Page{}, false, err
		}
		if isCrossLibraryBrowse(ctx) && q.Sort.IsLastViewed() {
			s.sortTitlesByLastViewed(ctx, v, permitted, q.Desc)
		} else if isCrossLibraryBrowse(ctx) && q.Sort == core.SortUpdated {
			SortBrowseTimes(permitted, q)
		} else if err := s.sortTitles(ctx, permitted, q); err != nil {
			return core.Page{}, false, err
		}
	}
	total := len(permitted)
	start := min(max(q.Offset, 0), total)
	end := total
	if q.Limit > 0 {
		end = min(start+q.Limit, total)
	}
	return core.Page{Items: permitted[start:end], Total: total}, true, nil
}

// MirrorCounts returns the indexed episode and franchise totals when the
// viewer has no per-title content cap or judged rule that would invalidate
// the mirror-wide tally.
func (s *Service) MirrorCounts(ctx context.Context, viewer *core.Viewer) (episodes, collections int, err error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if s == nil || s.d.Catalog == nil {
		return 0, 0, nil
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return 0, 0, err
	}
	if v.MaxContentRating != "" {
		return 0, 0, nil
	}
	if s.d.ViewerRules != nil {
		if _, judged := s.d.ViewerRules(v); judged {
			return 0, 0, nil
		}
	}
	counter, ok := s.d.Catalog.(interface {
		MirrorCounts(context.Context) (int, int, error)
	})
	if !ok {
		return 0, 0, nil
	}
	return counter.MirrorCounts(ctx)
}

// FavoriteCounts counts a viewer's visible favorite movies, series and
// episodes from their bounded favorite rows without walking any library.
func (s *Service) FavoriteCounts(ctx context.Context, viewer *core.Viewer) (movies, series, episodes int, err error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if s == nil || s.d.FavoriteTitleKeys == nil || s.d.CachedGetMany == nil {
		return 0, 0, 0, nil
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return 0, 0, 0, err
	}
	keys, _, err := s.d.FavoriteTitleKeys(ctx, v, maxIndexedExclusions)
	if err != nil || len(keys) == 0 {
		return 0, 0, 0, err
	}
	titles, err := s.d.CachedGetMany(ctx, keys)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, k := range keys {
		title, found := titles[k]
		if !found || !s.visible(ctx, v, &title) {
			continue
		}
		switch title.Type {
		case core.TypeMovie:
			movies++
		case core.TypeShow:
			series++
		case core.TypeEpisode:
			episodes++
		}
	}
	return movies, series, episodes, nil
}
