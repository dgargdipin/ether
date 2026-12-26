package core

import "context"

type boundedItemTotalsKey struct{}

// ItemTotalMatchLimit caps the SQL fallback when a maintained total cannot
// answer a client listing. The final row indicates that the cap was reached.
const ItemTotalMatchLimit = 1025

type firstPageItemTotalKey struct{}

func WithFirstPageItemTotal(ctx context.Context) context.Context {
	return context.WithValue(ctx, firstPageItemTotalKey{}, true)
}

func FirstPageItemTotal(ctx context.Context) bool {
	stable, _ := ctx.Value(firstPageItemTotalKey{}).(bool)
	return stable
}

// WithBoundedItemTotals limits catalogue counts for client item listings.
// Internal callers that need exact totals use the ordinary context.
func WithBoundedItemTotals(ctx context.Context) context.Context {
	return context.WithValue(ctx, boundedItemTotalsKey{}, true)
}

func BoundedItemTotals(ctx context.Context) bool {
	bounded, _ := ctx.Value(boundedItemTotalsKey{}).(bool)
	return bounded
}
