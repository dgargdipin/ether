package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

func (s *Service) WatchOrderNext(ctx context.Context, viewer *core.Viewer, from core.RatingKey, mixed bool) (*core.Title, bool) {
	if viewer == nil || s.d.WatchOrderEdge == nil || s.d.CachedGet == nil ||
		(from.Kind() != core.KindEpisode && (!mixed || from.Kind() != core.KindMovie)) {
		return nil, false
	}
	ctx = core.WithCatalogViewer(s.NoProviderWait(ctx), viewer)
	key, handled, err := s.d.WatchOrderEdge(ctx, from)
	if err != nil || !handled {
		return nil, false
	}
	if !mixed && key.Kind() != core.KindEpisode {
		return nil, false
	}
	visible := func(key core.RatingKey) *core.Title {
		title, err := s.d.CachedGet(ctx, key)
		if err != nil || title == nil || title.Released.After(s.d.Now()) || !s.d.Visibility.Visible(ctx, viewer, title) {
			return nil
		}
		return title
	}
	if visible(from) == nil || key == 0 {
		return nil, true
	}
	if s.d.WatchOrderAvailable != nil {
		if known, available := s.d.WatchOrderAvailable(ctx, key); known && !available {
			return nil, true
		}
	}
	return visible(key), true
}
