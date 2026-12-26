package perftrace

import "context"

type originKey struct{}

// WithOrigin names the work ctx carries: the background loop or component
// that started it ("flows", "notification delivery"), or the request
// surface ("http plex"). Set it where a loop starts; everything the loop
// does with ctx, including the goroutines it starts with it, carries the
// name. The database census (store.StartCensus) groups statements by it,
// and counts work without one as unattributed.
func WithOrigin(ctx context.Context, origin string) context.Context {
	if origin == "" {
		return ctx
	}
	return context.WithValue(ctx, originKey{}, origin)
}

// RestoreOrigin applies a previously captured origin, including an unnamed one.
func RestoreOrigin(ctx context.Context, origin string) context.Context {
	if Origin(ctx) == origin {
		return ctx
	}
	return context.WithValue(ctx, originKey{}, origin)
}

// Origin is the innermost name WithOrigin gave ctx, or "".
func Origin(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	origin, _ := ctx.Value(originKey{}).(string)
	return origin
}
