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

type tallyOnlyFacetRead struct{}

// WithTallyOnlyFacetReads narrows indexed facet reads further: a read the
// first-character tally cannot answer within its correction budget answers
// nothing, and no count starts outside the request either. A title browse
// in this context only reads a bounded window starting at its title bound.
func WithTallyOnlyFacetReads(ctx context.Context) context.Context {
	return context.WithValue(WithIndexedFacetReads(ctx), tallyOnlyFacetRead{}, true)
}

func TallyOnlyFacetReads(ctx context.Context) bool {
	return ctx.Value(tallyOnlyFacetRead{}) == true
}
