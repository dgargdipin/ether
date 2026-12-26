package core

import "context"

type clientCatalogueCountKey struct{}

// WithClientCatalogueCount bounds the fallback when a client asks for a
// cheap total and the maintained tallies cannot answer the filter.
func WithClientCatalogueCount(ctx context.Context) context.Context {
	return context.WithValue(ctx, clientCatalogueCountKey{}, true)
}

func ClientCatalogueCount(ctx context.Context) bool {
	enabled, _ := ctx.Value(clientCatalogueCountKey{}).(bool)
	return enabled
}

type exactListingTotalKey struct{}

// WithExactListingTotal requests a full viewer-scoped count for a paged listing.
func WithExactListingTotal(ctx context.Context) context.Context {
	return context.WithValue(ctx, exactListingTotalKey{}, true)
}

func ExactListingTotal(ctx context.Context) bool {
	exact, _ := ctx.Value(exactListingTotalKey{}).(bool)
	return exact
}
