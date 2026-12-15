package experience

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
)

// indexedEpisodeQuery selects explicit episode listings ordered by stored
// fields or watch state. Viewer groups rearrange these episodes without
// changing their underlying title, release date, or watch identity.
func indexedEpisodeQuery(q frontend.ItemQuery) bool {
	if !containsMediaType(q.Types, core.TypeEpisode) || q.Filter.Query != "" {
		return false
	}
	for _, typ := range q.Types {
		if typ != core.TypeMovie && typ != core.TypeEpisode {
			return false
		}
	}
	switch q.Sort {
	case "", core.SortKey, core.SortEpisodeSequence, core.SortPopularity, core.SortAdded, core.SortReleased, core.SortTitle, core.SortPlayed, core.SortLastViewed, core.SortUpdated:
		return true
	}
	return false
}

// indexedRecursivePage merges bounded stored-title pages. A recursive TV query
// must not expand every series (which refreshes seasons and can hold SQLite's
// writer while sign-ins wait). Catalogue child queries carry parent policy and
// availability in SQL; only the returned page needs host authorization.
func (s *Service) indexedRecursivePage(ctx context.Context, v *core.User, library *Library, q frontend.ItemQuery) (core.Page, bool, error) {
	return s.indexedChildPage(ctx, v, library, 0, q)
}

func (s *Service) indexedChildPage(ctx context.Context, v *core.User, library *Library, parentKey core.RatingKey, q frontend.ItemQuery) (core.Page, bool, error) {
	episodeListing := indexedEpisodeQuery(q) && s.d.StoredEpisodes.HiddenSpecials != nil
	plainFilter := q.Filter
	plainFilter.KnownAddedDate = false
	plainFilter.SaferPlexRating = false
	if s.d.StoredEpisodes.Searchable != nil && s.d.StoredEpisodes.Searchable() {
		// Match the stored episode's title in SQL before loading the page.
		plainFilter.Query = ""
	}
	// Premiere-date filters apply to the stored episode, not its parent.
	if len(q.Types) == 1 && q.Types[0] == core.TypeEpisode {
		plainFilter.ReleasedFilters = nil
	}
	if library == nil || (library.Type != core.TypeShow && library.Type != "") || (!q.Recursive && !(episodeListing && (library.Type == "" || parentKey.Kind() == core.KindSeason))) || q.Limit <= 0 || q.Season != nil || q.StartAt != 0 || q.AdjacentTo != 0 ||
		!plainRecursiveFilter(plainFilter, library.Type) || s.d.Browse == nil || s.d.PageExclusions == nil || s.d.ParentTitles == nil || !s.d.StoredEpisodes.complete() || (q.Favorite != nil && *q.Favorite) {
		return core.Page{}, false, nil
	}
	// Custom episode groups have synthetic children not in the stored index.
	if !episodeListing {
		if custom, err := s.d.StoredEpisodes.Customized(ctx, v); err != nil || custom {
			return core.Page{}, false, err
		}
	}
	types := q.Types
	if len(types) == 0 {
		if library.Type == "" {
			types = []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode}
		} else {
			types = []core.MediaType{core.TypeShow, core.TypeSeason, core.TypeEpisode}
		}
	}
	// Each type needs at most the requested window, never a library-size slice.
	window := max(q.Offset, 0) + q.Limit
	single := len(types) == 1
	keyRanges := q.Sort == core.SortKey && !single && !q.NoTotal
	remainingOffset, remainingLimit := max(q.Offset, 0), q.Limit
	if keyRanges {
		// Rating-key ranges don't overlap. Allocated episode keys also
		// follow the movie, show and season ranges.
		types = []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode}
		if q.Desc {
			slices.Reverse(types)
		}
		window = q.Limit
	}
	if single {
		window = q.Limit
	}
	rootTimeMerge := isCrossLibraryBrowse(ctx) && (q.Sort.IsLastViewed() || q.Sort == core.SortUpdated)
	if window > 1000 && !episodeListing && !rootTimeMerge {
		return core.Page{}, false, nil
	}
	var items []core.Title
	total, exact := 0, true
	seen := map[core.MediaType]bool{}
	for _, typ := range types {
		if keyRanges && len(q.Types) != 0 && !containsMediaType(q.Types, typ) {
			continue
		}
		allowedType := typ == core.TypeShow || typ == core.TypeSeason || typ == core.TypeEpisode || (library.Type == "" && typ == core.TypeMovie)
		if seen[typ] || containsMediaType(q.ExcludedTypes, typ) || !allowedType {
			continue
		}
		seen[typ] = true
		ex := s.d.PageExclusions(ctx, v, typ)
		if ex.Err != nil {
			return core.Page{}, true, ex.Err
		}
		filter := q.Filter
		filter.Type = typ
		if typ == core.TypeEpisode && episodeListing {
			hidden, err := s.d.StoredEpisodes.HiddenSpecials(ctx, v)
			if err != nil {
				return core.Page{}, true, err
			}
			filter.ExcludeKeys = append(append([]core.RatingKey(nil), filter.ExcludeKeys...), hidden...)
			filter.EpisodeShowKey = parentKey
			if parentKey.Kind() == core.KindSeason {
				filter.EpisodeShowKey, filter.EpisodeSeasonKey = parentKey.Parent(), parentKey
			}
		}
		filter, fits, none := viewerBrowseFilter(filter, v, ex, typ)
		if !fits {
			return core.Page{}, false, nil
		}
		if none {
			continue
		}
		if typ == core.TypeEpisode || typ == core.TypeSeason {
			child := filter
			child.ChildVisibility = nil
			filter.ChildVisibility = &child
		}
		filter, fits, none, err := s.userStateFilter(ctx, v, filter, q)
		if err != nil {
			return core.Page{}, true, err
		}
		if !fits {
			return core.Page{}, false, nil
		}
		if none {
			continue
		}
		offset := 0
		if single {
			offset = max(q.Offset, 0)
		}
		if keyRanges {
			offset, window = remainingOffset, max(remainingLimit, 1)
			if remainingLimit == 0 {
				offset = 0 // Only the total is needed from this type.
			}
		}
		bq := core.BrowseQuery{
			Filter: filter, Sort: q.Sort, Desc: q.Desc, Offset: offset, Limit: window, NoTotal: q.NoTotal,
			ListDisplayFacts: filter.Query == "" && typ == core.TypeEpisode && ex.AvailabilityInSQL && (s.d.Protocol == "jellyfin" || s.d.Protocol == "emby"),
		}
		if q.Sort.IsLastViewed() {
			bq.Sort, bq.SortLastViewed, bq.SortViewerID = core.SortTitle, true, v.ID
		}
		page, err := s.d.Browse(ctx, bq)
		if err != nil {
			return core.Page{}, true, err
		}
		// The catalogue caps one read at 500 root titles or 1,000 children.
		// Larger merge windows need more pages of just this type.
		if episodeListing || rootTimeMerge || keyRanges {
			batch := 1000
			if typ == core.TypeMovie || typ == core.TypeShow {
				batch = 500
			}
			for len(page.Items) < window && len(page.Items) >= batch && (!page.TotalExact || offset+len(page.Items) < page.Total) {
				bq.Offset, bq.Limit, bq.NoTotal = offset+len(page.Items), window-len(page.Items), true
				next, err := s.d.Browse(ctx, bq)
				if err != nil {
					return core.Page{}, true, err
				}
				page.Items = append(page.Items, next.Items...)
				if len(next.Items) < batch {
					break
				}
			}
			if q.NoTotal {
				page.Total = offset + len(page.Items)
			}
		}
		if keyRanges && remainingLimit == 0 {
			total += page.Total
			exact = exact && page.TotalExact
			continue
		}
		kept := page.Items
		check := q
		check.Types = []core.MediaType{typ}
		// The request filter may carry the library's own type stamp
		// (libraryBrowseFilter); the child type travels in Types, and a
		// show-stamped filter would fail every episode's match check.
		check.Filter.Type = ""
		if episodeListing {
			check.Watched, check.Resumable = nil, false // SQL already applied these predicates.
		}
		if typ == core.TypeEpisode || typ == core.TypeSeason {
			kept, err = s.visibleEpisodes(ctx, v, page.Items, check, ex.AvailabilityInSQL, library.Virtual)
			if err != nil {
				return core.Page{}, true, err
			}
		} else if !s.indexedPageHolds(ctx, v, page.Items, check, ex.AvailabilityInSQL) {
			// A policy race must not turn this request into a full library walk.
			kept = nil
		}
		items = append(items, kept...)
		total += page.Total
		exact = exact && page.TotalExact
		if keyRanges {
			remainingOffset = max(0, remainingOffset-page.Total)
			remainingLimit -= len(kept)
		}
	}
	if !single && !keyRanges {
		if q.Sort.IsLastViewed() || q.Sort == core.SortUpdated {
			SortBrowseTimes(items, q)
		} else if err := s.sortTitles(ctx, items, q); err != nil {
			return core.Page{}, true, err
		}
	}
	offset := max(q.Offset, 0)
	if single || keyRanges {
		offset = 0
	}
	return core.Page{Items: paging.Slice(items, offset, q.Limit), Total: total, TotalExact: exact}, true, nil
}

func (s *Service) indexedParentEpisodes(ctx context.Context, v *core.User, parent *core.Title, q frontend.ItemQuery) (core.Page, bool, error) {
	if (parent.Type != core.TypeSeason && (parent.Type != core.TypeShow || !q.Recursive)) ||
		!indexedEpisodeQuery(q) || s.d.StoredEpisodes.HiddenSpecials == nil || q.Limit <= 0 ||
		q.Season != nil || q.AdjacentTo != 0 || q.StartAt != 0 || q.Favorite != nil ||
		parent.EpisodeOrder.Source != "" && (parent.EpisodeOrder.Source != core.MetadataTMDB || parent.EpisodeOrder.Kind != core.OrderAired) {
		return core.Page{}, false, nil
	}
	played := q.Watched != nil && *q.Watched
	if parent.Type == core.TypeSeason {
		if parent.Key.Allocated() || parent.Season != parent.Key.Season() || parent.Key.Parent() != seriesOfTitle(*parent) || s.scheduleBlocked(ctx, v, parent.ShowKey) {
			return core.Page{}, false, nil
		}
	} else if q.Sort == "" && !played && !q.Resumable {
		// An unsorted show listing uses the viewer's presentation order.
		return core.Page{}, false, nil
	}
	if q.Sort == core.SortEpisodeSequence {
		if s.d.StoredEpisodes.Customized == nil {
			return core.Page{}, false, nil
		}
		if custom, err := s.d.StoredEpisodes.Customized(ctx, v); err != nil || custom {
			return core.Page{}, false, err
		}
		// Next Up considers aired episodes; the scheduled tail is not a candidate.
		return s.indexedChildPage(core.WithPublishedAvailability(ctx), v, &Library{Type: core.TypeShow}, parent.Key, q)
	}
	ctx = core.WithPublishedAvailability(ctx)
	library := &Library{Type: core.TypeShow}
	if played || q.Resumable || s.d.Scheduled == nil || (s.d.UpcomingEpisodesEnabled != nil && !s.d.UpcomingEpisodesEnabled()) {
		return s.indexedChildPage(ctx, v, library, parent.Key, q)
	}
	// Preserve the scheduled tail without reading the parent's aired
	// episodes. Only a nonempty tail needs a sorted merge.
	future, err := s.appendScheduled(ctx, v, parent, nil, q)
	if err != nil {
		return core.Page{}, true, err
	}
	if len(future) == 0 {
		return s.indexedChildPage(ctx, v, library, parent.Key, q)
	}
	prefix := q
	prefix.Offset = 0
	_, prefix.Limit = paging.Bounds(int(^uint(0)>>1), q.Offset, q.Limit)
	page, ok, err := s.indexedChildPage(ctx, v, library, parent.Key, prefix)
	if !ok || err != nil {
		return page, ok, err
	}
	items := append(page.Items, future...)
	if q.Sort.IsLastViewed() {
		s.sortTitlesByLastViewed(ctx, v, items, q.Desc)
	} else if err := s.sortTitles(ctx, items, q); err != nil {
		return core.Page{}, true, err
	}
	page.Items = paging.Slice(items, q.Offset, q.Limit)
	page.Total += len(future)
	return page, true, nil
}
