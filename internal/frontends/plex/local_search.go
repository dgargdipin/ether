package plex

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type localSearchSectionsKey struct{}

func localSearchSections(ctx context.Context) map[frontend.RatingKey]Section {
	sections, _ := ctx.Value(localSearchSectionsKey{}).(map[frontend.RatingKey]Section)
	return sections
}

// searchLocalTitles reads one ranked page per local library. Keep the
// library that admitted the key for Plex section attribution.
func (s *Server) searchLocalTitles(ctx context.Context, pr *Request, query string, limit int) ([]frontend.Title, map[frontend.RatingKey]Section, error) {
	sections := s.userSectionsCtx(ctx, pr.User)
	var out []frontend.Title
	admitted := make(map[frontend.RatingKey]Section)
	for _, sec := range sections {
		// Published Plex local-folder views are mixed movie and show sections.
		if !sec.Mixed {
			continue
		}
		scope, ok := s.sectionBrowseScope(ctx, sec, pr.User, frontend.Filter{})
		if !ok || len(scope.CatalogueSources) != 1 || !frontend.IsLocalCatalogueSource(scope.CatalogueSources[0]) {
			continue
		}
		page, err := s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), sec.IDString(), frontend.ItemQuery{
			Filter:        frontend.Filter{Query: query, SaferPlexRating: s.plexMetaOn()},
			CatalogueOnly: true,
			Limit:         limit,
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
			if item.SearchScore == 0 {
				item.SearchScore = fallbackTitleSearchScore(item.Title, query)
			}
			out = append(out, item)
		}
	}
	slices.SortStableFunc(out, func(a, b frontend.Title) int {
		return cmp.Compare(b.SearchScore, a.SearchScore)
	})
	return out, admitted, nil
}
