package core

import "context"

type smallHostHomeReadKey struct{}

// WithSmallHostHomeRead selects bounded catalogue work for a home request.
func WithSmallHostHomeRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, smallHostHomeReadKey{}, true)
}

func SmallHostHomeRead(ctx context.Context) bool {
	on, _ := ctx.Value(smallHostHomeReadKey{}).(bool)
	return on
}
