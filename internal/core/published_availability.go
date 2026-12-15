package core

import "context"

type publishedAvailabilityKey struct{}

// WithPublishedAvailability keeps a browse response on the same published
// availability evidence as its SQL page, including during DTO decoration.
func WithPublishedAvailability(ctx context.Context) context.Context {
	return context.WithValue(ctx, publishedAvailabilityKey{}, true)
}

func PublishedAvailability(ctx context.Context) bool {
	on, _ := ctx.Value(publishedAvailabilityKey{}).(bool)
	return on
}
