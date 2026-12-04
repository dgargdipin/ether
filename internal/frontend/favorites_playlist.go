package frontend

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// WithHiddenFavoritesPlaylist marks a request whose surface does not offer
// Favorites, so playlist reads leave out the compatibility Favorites
// playlist. Frontends reach core only through this package.
func WithHiddenFavoritesPlaylist(ctx context.Context) context.Context {
	return core.WithHiddenFavoritesPlaylist(ctx)
}
