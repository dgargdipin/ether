package experience

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

type CollectionLayoutDesigner interface {
	CollectionRows(context.Context, *core.CollectionPageLayout, time.Time, []core.Title, map[core.RatingKey]time.Time) []core.HomeRow
	CollectionPageFor(context.Context, *core.User, core.HubContext, string, core.RatingKey) (*core.CollectionPageLayout, error)
}

func (s *Service) OpenCollectionLayout(ctx context.Context, viewer *core.Viewer, device core.Device, key core.RatingKey, rowID string) (frontend.CollectionLayout, error) {
	var result frontend.CollectionLayout
	source, ok := s.d.Collections.(core.CollectionLayoutMembers)
	if rowID == "" || !ok || s.d.CollectionLayout == nil || s.d.CachedGetMany == nil {
		return result, core.ErrNotFound
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return result, err
	}
	ctx = core.WithCatalogViewer(s.NoProviderWait(ctx), v)
	hc := core.NewHubContext(s.d.Now(), device.Product, device.Platform, device.DeviceName)
	layout, err := s.d.CollectionLayout.CollectionPageFor(ctx, v, hc, rowID, key)
	if err != nil {
		return result, err
	}
	col, members, err := source.CollectionLayoutMembers(ctx, v, key)
	if err != nil {
		return result, err
	}
	if len(members) == 0 || !s.d.Visibility.CollectionAllowed(v, &col) {
		return result, core.ErrNotFound
	}
	keys := make([]core.RatingKey, 0, len(members))
	added := make(map[core.RatingKey]time.Time, len(members))
	for _, member := range members {
		keys = append(keys, member.Key)
		added[member.Key] = member.CatalogAddedAt
	}
	var titles []core.Title
	for part := range store.Chunks(keys, 200) {
		found, err := s.d.CachedGetMany(ctx, part)
		if err != nil {
			return result, err
		}
		batch := make([]core.Title, 0, len(part))
		for _, k := range part {
			if title, ok := found[k]; ok {
				batch = append(batch, title)
			}
		}
		if col.Upcoming {
			batch = s.d.Visibility.UpcomingItems(ctx, v, batch, s.d.Now)
		} else {
			batch, err = s.allowTitles(ctx, v, batch)
			if err != nil {
				return result, err
			}
		}
		titles = append(titles, batch...)
	}
	if len(titles) == 0 {
		return result, core.ErrNotFound
	}
	rows := s.d.CollectionLayout.CollectionRows(ctx, layout, hc.Now, titles, added)
	return frontend.CollectionLayout{Collection: col, Rows: rows}, nil
}
