package plugins

import "context"

type resolveCallbackKey struct{}

// WithResolveCallback stores a function that attaches a kind resolve's search
// state to a source callback context.
func WithResolveCallback(ctx context.Context, attach func(context.Context) context.Context) context.Context {
	return context.WithValue(ctx, resolveCallbackKey{}, attach)
}

// ResolveCallback returns the source callback's state attachment, if present.
func ResolveCallback(ctx context.Context) func(context.Context) context.Context {
	attach, _ := ctx.Value(resolveCallbackKey{}).(func(context.Context) context.Context)
	return attach
}
