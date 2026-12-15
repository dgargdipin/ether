package catalog

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

func yearHistoryOrder(q core.BrowseQuery) bool {
	return (q.Filter.Type == core.TypeMovie || q.Filter.Type == core.TypeShow) && len(q.SortTerms) == 3 &&
		q.SortTerms[0] == (core.BrowseSortTerm{Sort: core.SortYear, Desc: true}) &&
		q.SortTerms[1] == (core.BrowseSortTerm{Sort: core.SortLastViewed, Desc: true, MissingLast: true}) &&
		q.SortTerms[2] == (core.BrowseSortTerm{Sort: core.SortTitle})
}

// Read years in descending order and visit dated history before undated
// titles in each year. The year index gives the next nonempty bucket and
// the history index walks this viewer's timestamps without sorting all the
// titles in the year. One timestamp can still contain an arbitrarily large
// tie group: title and key break that tie exactly.
func (c *Catalog) browseYearHistoryPage(ctx context.Context, q core.BrowseQuery, where string, args []any, offset, limit int) ([]core.Title, error) {
	const yearIndex = "catalog_browse_mixed_year"
	from := c.sortPageFrom("t", yearIndex)
	viewer := q.SortViewerID
	if viewer == 0 {
		viewer = q.Filter.CatalogViewerID
	}
	var items []core.Title
	yearWhere, yearArgs := where, args
	for len(items) < limit {
		var year int
		err := c.db.QueryRowContext(ctx, "SELECT t.year FROM "+from+" WHERE "+yearWhere+" ORDER BY t.year DESC LIMIT 1", yearArgs...).Scan(&year)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		bucket := where + " AND t.year=?"
		bucketArgs := append(append([]any{}, args...), year)
		undated := " FROM " + from + " WHERE " + bucket
		if viewer > 0 {
			history := " FROM state_watch w" + c.indexedBy("state_watch_last_viewed") + c.orderedJoin() +
				"catalog_titles t ON t.key=w.rating_key WHERE w.user_id=? AND w.last_viewed_at>0 AND " + bucket
			historyArgs := append([]any{viewer}, bucketArgs...)
			dated, skip, err := c.readYearHistorySegment(ctx, history, "w.last_viewed_at DESC, t.sort_title, t.key", historyArgs, true, offset, limit-len(items))
			if err != nil {
				return nil, err
			}
			items = append(items, dated...)
			offset = skip
			if len(items) == limit {
				break
			}
			undated += " AND NOT EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=t.key AND w.last_viewed_at>0)"
			bucketArgs = append(bucketArgs, viewer)
		}
		tail, skip, err := c.readYearHistorySegment(ctx, undated, "t.sort_title, t.key", bucketArgs, false, offset, limit-len(items))
		if err != nil {
			return nil, err
		}
		items = append(items, tail...)
		offset = skip
		yearWhere = where + " AND t.year<?"
		yearArgs = append(append([]any{}, args...), year)
	}
	return items, nil
}

func (c *Catalog) readYearHistorySegment(ctx context.Context, from, order string, args []any, dated bool, offset, limit int) ([]core.Title, int, error) {
	cols := prefixedCols("t")
	if dated {
		cols += ", w.last_viewed_at"
	}
	query := "SELECT " + cols + from + " ORDER BY " + order + " LIMIT ? OFFSET ?"
	pageArgs := append(append([]any{}, args...), limit, offset)
	var items []core.Title
	var err error
	if dated {
		items, err = c.queryHistoryTitles(ctx, true, query, pageArgs...)
	} else {
		items, err = c.queryPagedTitles(ctx, query, pageArgs...)
	}
	if err != nil || len(items) != 0 || offset == 0 {
		return items, 0, err
	}

	// An empty page at a nonzero offset may have skipped this entire
	// segment. Count only enough matches to carry the remaining offset.
	var skipped int
	err = c.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT 1"+from+" LIMIT ?) skipped",
		append(append([]any{}, args...), offset)...).Scan(&skipped)
	return nil, offset - skipped, err
}
