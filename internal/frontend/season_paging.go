package frontend

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// PageFilteredChildren is used when the stored columns cannot express the
// visible coordinates or title comparisons. Offset counts only admitted rows.
// Keep one SQL batch and the requested window in memory while counting.
func PageFilteredChildren(ctx context.Context, request core.BrowseQuery,
	browse func(context.Context, core.BrowseQuery) (core.Page, error),
	filter func(context.Context, []core.Title) ([]core.Title, error),
) (core.Page, error) {
	query := request
	query.Offset, query.Limit, query.NoTotal = 0, 500, true
	var result core.Page
	for {
		batch, err := browse(ctx, query)
		if err != nil {
			return core.Page{}, err
		}
		kept, err := filter(ctx, batch.Items)
		if err != nil {
			return core.Page{}, err
		}
		for _, child := range kept {
			if result.Total >= request.Offset && len(result.Items) < request.Limit {
				result.Items = append(result.Items, child)
			}
			result.Total++
		}
		if len(batch.Items) < query.Limit {
			result.TotalExact = true
			return result, nil
		}
		if core.BoundedItemTotals(ctx) && request.Limit > 0 &&
			result.Total > request.Offset+request.Limit {
			return result, nil
		}
		if request.NoTotal && len(result.Items) == request.Limit {
			return result, nil
		}
		query.Offset += len(batch.Items)
	}
}
