package pluginitems

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type releaseBrowseRange struct {
	where string
	args  []any
}

// The existing cursor carries the signed release timestamp. Zero identifies
// the final segment, so the wire encoding needs no new field.
func releaseBrowseRanges(plan browseQueryPlan, cursor browseCursor, desc bool) []releaseBrowseRange {
	alias := "i"
	if plan.collectionID > 0 {
		alias = "r"
	}
	segments := core.ReleaseDateRanges(desc)
	current := ">0"
	if cursor.IntVal < 0 {
		current = "<0"
	} else if cursor.IntVal == 0 {
		current = "=0"
	}
	started := cursor.ItemRef == ""
	var ranges []releaseBrowseRange
	for _, segment := range segments {
		boundary := !started && segment == current
		if !started && !boundary {
			continue
		}
		started = true
		column := alias + ".released"
		where := plan.baseWhere + " AND " + column + segment
		args := plan.baseArgs
		if boundary {
			if cursor.IntVal == 0 {
				where += " AND " + alias + ".item_ref>?"
				args = append(append([]any(nil), args...), cursor.ItemRef)
			} else {
				op := ">"
				if desc {
					op = "<"
				}
				// Separate the rest of the tie from the next dates. Each
				// statement can seek directly to its start in the index.
				tie := where + " AND " + column + "=? AND " + alias + ".item_ref>?"
				tieArgs := append(append([]any(nil), args...), cursor.IntVal, cursor.ItemRef)
				ranges = append(ranges, releaseBrowseRange{tie, tieArgs})
				where += " AND " + column + op + "?"
				args = append(append([]any(nil), args...), cursor.IntVal)
			}
		}
		ranges = append(ranges, releaseBrowseRange{where, args})
	}
	return ranges
}

func (s *Service) browseReleased(ctx context.Context, plan browseQueryPlan, cursor browseCursor, desc bool, limit int) ([]core.KindItem, error) {
	isPG := store.DialectOf(s.db) == store.Postgres
	order := browseOrderBy("released", desc)
	var items []core.KindItem
	for _, span := range releaseBrowseRanges(plan, cursor, desc) {
		query, args := plan.pageSQLAndArgs(isPG, prefixedItemCols("i."), span.where, span.args, order, limit-len(items))
		page, err := s.queryItems(ctx, query, args, false)
		if err != nil {
			return nil, err
		}
		items = append(items, page...)
		if len(items) == limit {
			break
		}
	}
	return items, nil
}

func (s *Service) skipReleased(ctx context.Context, plan browseQueryPlan, cursor browseCursor, desc bool, n int) (string, int, bool, error) {
	isPG := store.DialectOf(s.db) == store.Postgres
	order := browseOrderBy("released", desc)
	cols := "i.item_ref,i.released"
	if plan.collectionID > 0 {
		cols = strings.ReplaceAll(cols, "i.", "r.")
	}
	var ref string
	var value browseSortValue
	skipped := 0
	for _, span := range releaseBrowseRanges(plan, cursor, desc) {
		query, args := plan.pageSQLAndArgs(isPG, cols, span.where, span.args, order, n-skipped+1)
		rows, err := s.catalogueReader(ctx).QueryContext(ctx, query, args...)
		if err != nil {
			return "", 0, false, err
		}
		for rows.Next() {
			if skipped == n {
				rows.Close()
				return encodeBrowseCursor(newBrowseCursor("released", desc, ref, value)), n, true, nil
			}
			if err := rows.Scan(&ref, &value.Int); err != nil {
				rows.Close()
				return "", 0, false, err
			}
			skipped++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return "", 0, false, err
		}
	}
	return "", skipped, true, nil
}

func init() {
	store.Register("pluginitems", 52, `
CREATE INDEX IF NOT EXISTS plugin_items_released_ascending ON plugin_items(library_id,released ASC,item_ref ASC);
CREATE INDEX IF NOT EXISTS plugin_collection_rating_released_desc ON plugin_collection_items(collection_id,library_id,rating_level,released DESC,item_ref ASC) WHERE live=1;
CREATE INDEX IF NOT EXISTS plugin_collection_score_released_desc ON plugin_collection_items(collection_id,library_id,score_band,released DESC,item_ref ASC) WHERE live=1;`)
}
