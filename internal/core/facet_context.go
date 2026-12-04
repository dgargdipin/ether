package core

import "context"

type indexedFacetRead struct{}

// WithIndexedFacetReads limits a request to maintained facet tallies and
// current cached vocabularies. A cold count can run outside the request.
func WithIndexedFacetReads(ctx context.Context) context.Context {
	return context.WithValue(ctx, indexedFacetRead{}, true)
}

func IndexedFacetReads(ctx context.Context) bool {
	return ctx.Value(indexedFacetRead{}) == true
}
