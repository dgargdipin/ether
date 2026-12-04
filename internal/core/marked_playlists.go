package core

import (
	"context"
	"database/sql"
)

// MarkedPlaylists provides stable, per-viewer playlist identities independent of names.
type MarkedPlaylists interface {
	MarkedPlaylist(context.Context, int64, string) (*Playlist, error)
	EnsureMarkedPlaylist(context.Context, int64, string, string) (*Playlist, error)
}

// TransactionalMarkedPlaylists joins marked-playlist creation to an existing shared database transaction.
type TransactionalMarkedPlaylists interface {
	EnsureMarkedPlaylistTx(context.Context, *sql.Tx, int64, string, string) (RatingKey, error)
	DeleteMarkedPlaylistTx(context.Context, *sql.Tx, int64, string) error
	MarkedPlaylistKeyTx(context.Context, *sql.Tx, int64, string) (RatingKey, error)
}

type hideFavoritesPlaylistKey struct{}

// WithHiddenFavoritesPlaylist suppresses the compatibility playlist for
// this request while leaving the viewer's favorite signals intact.
func WithHiddenFavoritesPlaylist(ctx context.Context) context.Context {
	return context.WithValue(ctx, hideFavoritesPlaylistKey{}, true)
}

func FavoritesPlaylistHidden(ctx context.Context) bool {
	hidden, _ := ctx.Value(hideFavoritesPlaylistKey{}).(bool)
	return hidden
}
