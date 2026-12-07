package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

var _ frontend.TitleSetFilterReader = (*Service)(nil)

func (s *Service) MatchTitleSet(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey, f core.Filter) (map[core.RatingKey]bool, error) {
	if s.d.MatchTitleKeys == nil {
		return nil, core.ErrNotAvailable
	}
	f.IncludeKeys, f.LocalOnly = keys, true
	return s.d.MatchTitleKeys(core.WithCatalogViewer(ctx, viewer), f)
}

func (s *Service) TitleSetFacets(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey, kind string) ([]core.FacetValue, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	if s.d.FacetFilter == nil {
		return nil, core.ErrNotAvailable
	}
	name := kind
	if kind == "studio" {
		name = "studioAll"
	}
	values, err := s.d.FacetFilter(core.WithCatalogViewer(ctx, viewer), core.Filter{IncludeKeys: keys, LocalOnly: true}, name)
	for n := range values {
		values[n].ID = facetID(kind, values[n].Key)
	}
	return values, err
}

func (s *Service) TitleSetPersonKey(ctx context.Context, id string) (int64, error) {
	key, ok, err := s.personFacetTMDB(ctx, id)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, core.ErrNotFound
	}
	return key, nil
}
