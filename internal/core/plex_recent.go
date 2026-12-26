package core

import "context"

type plexHomeRecentlyAddedKey struct{}

// WithPlexHomeRecentlyAdded marks a native browse for the Plex home feed.
func WithPlexHomeRecentlyAdded(ctx context.Context) context.Context {
	return context.WithValue(ctx, plexHomeRecentlyAddedKey{}, true)
}

func PlexHomeRecentlyAdded(ctx context.Context) bool {
	recent, _ := ctx.Value(plexHomeRecentlyAddedKey{}).(bool)
	return recent
}
