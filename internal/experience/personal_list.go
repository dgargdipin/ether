package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Service) PersonalList(ctx context.Context, viewer *core.Viewer, device core.Device, kind frontend.PersonalList, q frontend.PageQuery) (frontend.PersonalListPage, error) {
	ctx = s.NoProviderWait(core.WithCatalogViewer(ctx, viewer))
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.PersonalListPage{}, err
	}
	if q.Limit < 1 || q.Limit > 200 || q.Offset < 0 || q.Offset > int(^uint(0)>>1)-q.Limit {
		return frontend.PersonalListPage{}, core.ErrNotAvailable
	}
	switch kind {
	case frontend.FavoritesList:
		if s.d.FavoriteKeysPage != nil {
			keys, all, err := s.d.FavoriteKeysPage(ctx, v, q.Offset, q.Limit)
			return membershipKeyPage(q, keys, !all, err)
		}
	case frontend.WatchlistList:
		if s.d.WatchlistPage != nil {
			return s.d.WatchlistPage(ctx, v, q.Offset, q.Limit, device.Language)
		}
	case frontend.NotInterestedList:
		if s.d.NotInterestedKeysPage != nil {
			keys, more, err := s.d.NotInterestedKeysPage(ctx, v, q.Offset, q.Limit)
			return membershipKeyPage(q, keys, more, err)
		}
	}
	return frontend.PersonalListPage{}, core.ErrNotAvailable
}

func membershipKeyPage(q frontend.PageQuery, keys []core.RatingKey, more bool, err error) (frontend.PersonalListPage, error) {
	if err != nil {
		return frontend.PersonalListPage{}, err
	}
	page := frontend.PersonalListPage{Keys: keys}
	if more {
		if len(keys) == 0 || len(keys) > q.Limit {
			return frontend.PersonalListPage{}, core.ErrNotAvailable
		}
		page.NextOffset = q.Offset + len(keys)
	}
	return page, nil
}

var _ frontend.PersonalListReader = (*Service)(nil)
