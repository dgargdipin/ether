package experience

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Service) membership(ctx context.Context, viewer *core.Viewer, key core.RatingKey, source func(context.Context, *core.User, core.RatingKey) (frontend.Membership, error), omitPluginFavoriteDenial bool) (frontend.Membership, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.Membership{}, err
	}
	if _, err = s.item(ctx, v, key); err != nil {
		return frontend.Membership{}, err
	}
	if source == nil {
		return frontend.Membership{}, core.ErrNotAvailable
	}
	result, err := source(ctx, v, key)
	if err != nil {
		// A browsable plugin item can be ineligible for favorites. The
		// viewer and item checks still govern access to membership.
		if !omitPluginFavoriteDenial || !key.IsPluginKey() || !errors.Is(err, favorites.ErrForbidden) {
			return frontend.Membership{}, err
		}
		s.logPluginEnrichError("favorites", key, err)
		result = frontend.Membership{}
	}
	// Membership is viewer-private: do not return a stored fact if policy or
	// membership was revoked while the store lookup was in flight.
	current, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.Membership{}, err
	}
	if _, err = s.item(ctx, current, key); err != nil {
		return frontend.Membership{}, err
	}
	if !result.Present {
		result.AddedAt = nil
	}
	return result, nil
}

func (s *Service) FavoriteItem(ctx context.Context, viewer *core.Viewer, _ core.Device, key core.RatingKey) (frontend.Membership, error) {
	return s.membership(ctx, viewer, key, s.d.FavoriteMembership, true)
}

func (s *Service) WatchlistItem(ctx context.Context, viewer *core.Viewer, _ core.Device, key core.RatingKey) (frontend.Membership, error) {
	return s.membership(ctx, viewer, key, s.d.WatchlistMembership, false)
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
