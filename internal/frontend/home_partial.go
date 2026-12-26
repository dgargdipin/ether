package frontend

import "context"

type homePartialKey struct{}

// WithHomePartial installs a sink for a protocol-shaped response that has
// already been filtered for the authenticated viewer.
func WithHomePartial(ctx context.Context, publish func([]byte)) context.Context {
	return context.WithValue(ctx, homePartialKey{}, publish)
}

// PublishHomePartial shares a snapshot of the useful work completed so far.
// The caller must leave the encoded bytes immutable.
func PublishHomePartial(ctx context.Context, body []byte) {
	if publish, ok := ctx.Value(homePartialKey{}).(func([]byte)); ok {
		publish(body)
	}
}
