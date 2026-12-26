package experience

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
)

func searchWindowPage(query string, items []core.Title, q frontend.ItemQuery, pending, exact bool) frontend.SearchPage {
	start, end := paging.Bounds(len(items), q.Offset, q.Limit)
	continuation := frontend.ContinuationExhausted
	if end < len(items) {
		continuation = frontend.ContinuationMore
	} else if pending {
		continuation = frontend.ContinuationUnknown
	}
	page := frontend.SearchPage{
		Page:         core.Page{Items: items[start:end], Total: len(items), TotalExact: exact},
		TotalExact:   exact,
		Continuation: continuation,
		Pending:      pending,
		Rank:         make([]frontend.SearchRank, 0, len(items)),
	}
	if q.CountOnly {
		page.Page.Items = nil
	}
	matchesExactTitle := catalog.ExactTitleMatcher(query)
	for _, title := range items {
		page.Rank = append(page.Rank, frontend.SearchRank{
			Key: title.Key, ExactTitle: matchesExactTitle(title),
		})
	}
	return page
}

func searchScopeType(mt, typ core.MediaType) bool {
	return mt == "" || mt == typ || mt == core.TypeShow && (typ == core.TypeSeason || typ == core.TypeEpisode)
}

// Check only the ranked keys against library membership. A built-in view
// without membership constraints retains provider hits as well as local hits.
func (s *Service) searchScopeItems(ctx context.Context, v *core.User, lib core.Library, items []core.Title) ([]core.Title, error) {
	if len(items) == 0 {
		return items, nil
	}
	if lib.Source == core.LibraryCollection && lib.CollectionID <= 0 {
		return nil, nil
	}
	filter := s.libraryBrowseFilter(ctx, v, lib, core.Filter{LocalOnly: true})
	if !filterHasLibraryScope(filter) {
		return items, nil
	}
	keys := make([]core.RatingKey, 0, len(items))
	for _, title := range items {
		keys = append(keys, title.Key)
	}
	members, scoped, err := s.LibraryMembers(ctx, lib.ID, keys)
	if err != nil {
		return nil, err
	}
	if !scoped {
		if s.d.Browse == nil {
			return nil, core.ErrNotAvailable
		}
		// The type was checked before the candidate cut. Include child
		// matches in show libraries as well as show rows.
		filter.Type = ""
		filter.IncludeKeys = keys
		read := core.WithSearchLocalOnly(core.WithSearchSummaryFacts(ctx))
		page, err := s.d.Browse(read, core.BrowseQuery{Filter: filter, Limit: len(keys), NoTotal: true})
		if err != nil {
			return nil, err
		}
		members = make(map[core.RatingKey]bool, len(page.Items))
		for _, title := range page.Items {
			members[title.Key] = true
		}
	}
	return slices.DeleteFunc(items, func(t core.Title) bool { return !members[t.Key] }), nil
}

// exactEpisodeShows adds parent shows to a Shows-only query. Both the
// matching episode and its parent must pass the viewer's own visibility rules.
func (s *Service) exactEpisodeShows(ctx context.Context, v *core.User, query string) ([]core.Title, error) {
	const episodeWindow = 24
	ctx = core.WithSearchLocalOnly(ctx)
	episodes, err := s.d.Search.Catalog(ctx, query, []core.MediaType{core.TypeEpisode}, episodeWindow)
	if err != nil {
		return nil, err
	}
	match := catalog.ExactTitleMatcher(query)
	episodes = slices.DeleteFunc(episodes, func(t core.Title) bool { return t.ShowKey == 0 || !match(t) })
	episodes, err = s.visibleCandidates(ctx, v, episodes)
	if err != nil || len(episodes) == 0 {
		return nil, err
	}
	keys := make([]core.RatingKey, 0, len(episodes))
	for _, episode := range episodes {
		if !slices.Contains(keys, episode.ShowKey) {
			keys = append(keys, episode.ShowKey)
		}
	}
	if s.d.CachedGetMany == nil {
		return nil, nil
	}
	rows, err := s.d.CachedGetMany(ctx, keys)
	if err != nil {
		return nil, err
	}
	parents := make([]core.Title, 0, len(keys))
	for _, key := range keys {
		if parent, ok := rows[key]; ok && parent.Type == core.TypeShow {
			parents = append(parents, parent)
		}
	}
	parents, err = s.visibleCandidates(ctx, v, parents)
	if err != nil {
		return nil, err
	}
	name := strings.Join(core.FoldSearchWords(query), " ")
	for i := range parents {
		parents[i].SearchExactName = name
		parents[i].SearchScore = 1
	}
	return parents, nil
}

func canonicalSearchWindowPage(selection core.CanonicalSearchPage, q frontend.ItemQuery, pending bool) frontend.SearchPage {
	_, end := paging.Bounds(selection.Total, q.Offset, q.Limit)
	continuation := frontend.ContinuationExhausted
	if end < selection.Total {
		continuation = frontend.ContinuationMore
	} else if pending {
		continuation = frontend.ContinuationUnknown
	}
	rank := make([]frontend.SearchRank, len(selection.Items))
	for i, title := range selection.Items {
		rank[i] = frontend.SearchRank{Key: title.Key, ExactTitle: max(0, q.Offset)+i < selection.ExactTitlePrefix}
	}
	return frontend.SearchPage{
		Page:             core.Page{Items: selection.Items, Total: selection.Total},
		Rank:             rank,
		ExactTitlePrefix: &selection.ExactTitlePrefix,
		Continuation:     continuation,
		Pending:          pending,
	}
}
