package app

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type frontendHomePlaylists struct{ app *App }

func (p frontendHomePlaylists) HomePlaylistCards(ctx context.Context, viewerID int64, section int, library frontend.LibraryID, media frontend.MediaType, filter *frontend.Filter, limit int) ([]frontend.HomePlaylistCard, error) {
	// Favorites is a projected playlist. Its membership is not part of
	// the indexed playlist table, so use the regular projection when present.
	marked, ok := p.app.state.Playlists().(core.MarkedPlaylists)
	if ok && !core.FavoritesPlaylistHidden(ctx) {
		if _, err := marked.MarkedPlaylist(ctx, viewerID, "favorites"); !errors.Is(err, core.ErrNotFound) {
			if err != nil {
				return nil, err
			}
			return nil, frontend.ErrUnsupported
		}
	}
	var predicate string
	var args []any
	if filter != nil {
		var err error
		predicate, args, err = p.app.catalog.HomeMembershipWhere(ctx, *filter)
		if err != nil {
			return nil, err
		}
	}
	return p.app.state.HomePlaylistCards(ctx, viewerID, section, library, media, predicate, args, limit)
}
