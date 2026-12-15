package catalog

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// ContinueSuccessorRows uses the stored successor walk with one policy row
// per candidate. Only candidates whose availability depends on full metadata
// need it before selection. The caller hydrates selected partial rows.
func (c *Catalog) ContinueSuccessorRows(ctx context.Context, episodes []core.RatingKey, skipWatchedFor *int64, needsDetails func(core.Title) bool, partial map[core.RatingKey]bool) (map[core.RatingKey]*core.Title, error) {
	return c.nextStoredEpisodes(ctx, episodes, skipWatchedFor, func(ctx context.Context, keys []any) ([]core.Title, error) {
		items, err := c.readVisibilityRowFacts(ctx, keys, core.VisibilityFacts, true, true)
		if err != nil {
			return nil, err
		}
		if err := c.ProjectEpisodeTitles(ctx, items); err != nil {
			return nil, err
		}
		var full []any
		out := items[:0]
		for _, item := range items {
			if needsDetails != nil && needsDetails(item) {
				full = append(full, int64(item.Key))
				continue
			}
			partial[item.Key] = true
			out = append(out, item)
		}
		if len(full) == 0 {
			return out, nil
		}
		details, err := c.storedSuccessorDetails(ctx, full)
		return append(out, details...), err
	})
}

// CompleteContinueSuccessors fills in the metadata of the selected candidates
// in their existing order. A title removed since selection is omitted.
func (c *Catalog) CompleteContinueSuccessors(ctx context.Context, items []core.Title, partial map[core.RatingKey]bool) ([]core.Title, error) {
	var keys []any
	for _, item := range items {
		if partial[item.Key] {
			keys = append(keys, int64(item.Key))
		}
	}
	if len(keys) == 0 {
		return items, nil
	}
	details, err := c.storedSuccessorDetails(ctx, keys)
	if err != nil {
		return nil, err
	}
	byKey := make(map[core.RatingKey]core.Title, len(details))
	for _, item := range details {
		if c.visibleTitle(&item) {
			byKey[item.Key] = item
		}
	}
	out := items[:0]
	for _, item := range items {
		if partial[item.Key] {
			full, ok := byKey[item.Key]
			if !ok {
				continue
			}
			item = full
		}
		out = append(out, item)
	}
	return out, nil
}

func (c *Catalog) storedSuccessorDetails(ctx context.Context, keys []any) ([]core.Title, error) {
	return c.queryPagedTitles(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE key IN (`+placeholders(len(keys))+`)`, keys...)
}
