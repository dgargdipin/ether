package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

const PlaylistExpandLimit = frontend.PlaylistExpandLimit

// PlaylistSelection expands containers through viewer-bound metadata sources.
// URI parsing and playlist presentation belong to the requesting adapter.
type PlaylistSelection struct {
	Playlists     core.Playlists
	Collections   core.Collections
	Visibility    Visibility
	Children      func(context.Context, core.RatingKey) ([]core.Title, error)
	Grandchildren func(context.Context, core.RatingKey) ([]core.Title, error)
}

func (s PlaylistSelection) Get(ctx context.Context, viewer *core.User, key core.RatingKey) (*core.Playlist, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if s.Playlists == nil || viewer == nil {
		return nil, core.ErrNotFound
	}
	return s.Playlists.Get(ctx, viewer.ID, key)
}
func (s PlaylistSelection) Expand(ctx context.Context, viewer *core.User, key core.RatingKey) ([]core.RatingKey, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	switch key.Kind() {
	case core.KindShow, core.KindSeason:
		ctx = core.WithColdDetail(ctx, key)
		load := s.Children
		if key.Kind() == core.KindShow {
			ctx = core.WithCompleteEpisodeList(ctx, key)
			load = s.Grandchildren
		}
		titles, err := load(ctx, key)
		if err != nil {
			return nil, err
		}
		out := make([]core.RatingKey, 0, len(titles))
		for _, title := range titles {
			if s.Visibility.TitleAllowedContext(ctx, viewer, &title) {
				out = append(out, title.Key)
			}
		}
		return out, nil
	case core.KindCollection, core.KindSmart:
		if s.Collections == nil {
			return nil, core.ErrNotFound
		}
		page, err := s.Collections.Items(ctx, viewer, key, 0, PlaylistExpandLimit)
		if err != nil {
			return nil, err
		}
		var out []core.RatingKey
		for _, title := range page.Items {
			keys, err := s.Expand(ctx, viewer, title.Key)
			if err == nil {
				out = append(out, keys...)
			}
		}
		return out, nil
	case core.KindPlaylist:
		playlist, err := s.Get(ctx, viewer, key)
		if err != nil {
			return nil, err
		}
		return append([]core.RatingKey(nil), playlist.Items...), nil
	}
	return []core.RatingKey{key}, nil
}
