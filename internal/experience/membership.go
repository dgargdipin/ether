package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Service) membership(ctx context.Context, viewer *core.Viewer, key core.RatingKey, source func(context.Context, *core.User, core.RatingKey) (frontend.Membership, error), omitPluginErrField string) (frontend.Membership, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.Membership{}, err
	}
	if _, err = s.item(ctx, v, key); err != nil {
		return frontend.Membership{}, core.ErrNotFound
	}
	if source == nil {
		return frontend.Membership{}, core.ErrNotAvailable
	}
	result, err := source(ctx, v, key)
	if err != nil {
		if key.IsPluginKey() && omitPluginErrField != "" {
			s.logPluginEnrichError(omitPluginErrField, key, err)
			return frontend.Membership{}, nil
		}
		return frontend.Membership{}, err
	}
	// Membership is viewer-private: do not return a stored fact if policy or
	// membership was revoked while the store lookup was in flight.
	current, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.Membership{}, err
	}
	if _, err = s.item(ctx, current, key); err != nil {
		return frontend.Membership{}, core.ErrNotFound
	}
	if !result.Present {
		result.AddedAt = nil
	}
	return result, nil
}

func (s *Service) FavoriteItem(ctx context.Context, viewer *core.Viewer, _ core.Device, key core.RatingKey) (frontend.Membership, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	return s.membership(ctx, viewer, key, s.d.FavoriteMembership, "favorites")
}

func (s *Service) WatchlistItem(ctx context.Context, viewer *core.Viewer, _ core.Device, key core.RatingKey) (frontend.Membership, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	return s.membership(ctx, viewer, key, s.d.WatchlistMembership, "watchlist")
}

var _ frontend.MembershipReader = (*Service)(nil)

// WatchlistPage returns one page of the viewer's own watchlist titles,
// most recently added first, filtered to titles visible to this viewer.
// The offset counts visible titles only; one extra title reports has_more.
func (s *Service) WatchlistPage(ctx context.Context, viewer *core.Viewer, _ core.Device, offset, limit int) ([]frontend.Title, bool, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, false, err
	}
	if s.d.WatchlistOrderedKeys == nil {
		return nil, false, core.ErrNotAvailable
	}
	keys, err := s.d.WatchlistOrderedKeys(ctx, v)
	if err != nil {
		return nil, false, err
	}
	out := []frontend.Title{}
	seen := 0
	for _, key := range keys {
		t, err := s.item(ctx, v, key)
		if err != nil {
			continue
		}
		seen++
		if seen <= offset {
			continue
		}
		out = append(out, *t)
		if len(out) > limit {
			return out[:limit], true, nil
		}
	}
	return out, false, nil
}
