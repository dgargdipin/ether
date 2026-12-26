package frontend

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// WithPlexHomeRecentlyAdded marks a native browse for the Plex home feed.
func WithPlexHomeRecentlyAdded(ctx context.Context) context.Context {
	return core.WithPlexHomeRecentlyAdded(ctx)
}
