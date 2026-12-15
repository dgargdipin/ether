package experience

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
)

// Use the same source budget for every request for a query. The catalogue
// returns candidate facts where supported, so only the selected page needs
// full details. Typeahead owns a smaller, separately bounded generation.
const searchWindowLimit = 1000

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
