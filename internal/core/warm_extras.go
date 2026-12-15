package core

import "context"

type warmExtrasKey struct{}

// WithWarmExtras marks work that belongs to an optional playback warm-up.
func WithWarmExtras(ctx context.Context) context.Context {
	return context.WithValue(ctx, warmExtrasKey{}, true)
}

func IsWarmExtras(ctx context.Context) bool {
	return ctx.Value(warmExtrasKey{}) == true
}
