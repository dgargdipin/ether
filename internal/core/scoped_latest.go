package core

import "context"

type embyUserLatestKey struct{}

// WithEmbyUserLatest marks an Emby Latest request made through the user path.
func WithEmbyUserLatest(ctx context.Context) context.Context {
	return context.WithValue(ctx, embyUserLatestKey{}, true)
}

func EmbyUserLatest(ctx context.Context) bool {
	enabled, _ := ctx.Value(embyUserLatestKey{}).(bool)
	return enabled
}
