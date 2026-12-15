package plex

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type localSearchSectionsKey struct{}

func localSearchSections(ctx context.Context) map[frontend.RatingKey]Section {
	sections, _ := ctx.Value(localSearchSectionsKey{}).(map[frontend.RatingKey]Section)
	return sections
}

// searchLocalTitles checks indexed title hits against the viewer's published
// local libraries. LibraryItems receives only the matched keys, so it can
// apply the same policy as section search without walking the library.
func (s *Server) searchLocalTitles(ctx context.Context, pr *Request, query string, limit int) ([]frontend.Title, map[frontend.RatingKey]Section, error) {
	catalog, ok := s.catalog().(frontend.LocalSearchMembershipCatalog)
	if !ok {
		return nil, nil, nil
	}
	var sections []Section
	var sources []string
	for _, sec := range s.userSectionsCtx(ctx, pr.User) {
		// Published Plex local-folder views are mixed movie and show sections.
		if !sec.Mixed {
			continue
		}
		scope, ok := s.sectionBrowseScope(ctx, sec, pr.User, frontend.Filter{})
		if ok && len(scope.CatalogueSources) == 1 && frontend.IsLocalCatalogueSource(scope.CatalogueSources[0]) {
			sections = append(sections, sec)
			sources = append(sources, scope.CatalogueSources[0])
		}
	}
	hits, err := catalog.LocalSearchMemberships(ctx, query, sources, limit)
	if err != nil {
		return nil, nil, err
	}
	var out []frontend.Title
	admitted := make(map[frontend.RatingKey]Section)
	for i, sec := range sections {
		scores := hits[sources[i]]
		keys := slices.Sorted(maps.Keys(scores))
		for batch := range slices.Chunk(keys, 200) {
			page, err := s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), sec.IDString(), frontend.ItemQuery{
				Filter:        frontend.Filter{IncludeKeys: batch, SaferPlexRating: s.plexMetaOn()},
				CatalogueOnly: true,
				Limit:         len(batch),
				NoTotal:       true,
			})
			if errors.Is(err, frontend.ErrNotFound) {
				continue // The section may have been removed during the request.
			}
			if err != nil {
				return nil, nil, err
			}
			for _, item := range page.Items {
				if _, exists := admitted[item.Key]; exists {
					continue
				}
				admitted[item.Key] = sec
				item.SearchScore = scores[item.Key]
				if item.SearchScore == 0 {
					item.SearchScore = fallbackTitleSearchScore(item.Title, query)
				}
				out = append(out, item)
			}
		}
	}
	slices.SortStableFunc(out, func(a, b frontend.Title) int {
		return cmp.Compare(b.SearchScore, a.SearchScore)
	})
	return out, admitted, nil
}
