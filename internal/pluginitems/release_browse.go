package pluginitems

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type browseRange struct {
	where string
	args  []any
}

type shelfDigitalRelease struct {
	cutoff, now int64
	upcoming    bool
}

// The existing cursor carries the signed release timestamp. Zero identifies
// the final segment, so the wire encoding needs no new field.
func releaseBrowseRanges(plan browseQueryPlan, cursor browseCursor, desc bool) []browseRange {
	alias := "i"
	if plan.collectionID > 0 {
		alias = "r"
	}
	if window := plan.shelfDigital; window != nil && cursor.ItemRef == "" {
		col := alias + ".released"
		old := browseRange{plan.baseWhere + " AND " + col + ">0 AND " + col + "<?",
			append(append([]any(nil), plan.baseArgs...), window.cutoff)}
		if !window.upcoming {
			return []browseRange{old}
		}
		future := browseRange{plan.baseWhere + " AND " + col + ">?",
			append(append([]any(nil), plan.baseArgs...), max(0, window.now))}
		if desc {
			return []browseRange{future, old}
		}
		return []browseRange{old, future}
	}
	segments := core.ReleaseDateRanges(desc)
	current := ">0"
	if cursor.IntVal < 0 {
		current = "<0"
	} else if cursor.IntVal == 0 {
		current = "=0"
	}
	started := cursor.ItemRef == ""
	var ranges []browseRange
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
				ranges = append(ranges, browseRange{tie, tieArgs})
				where += " AND " + column + op + "?"
				args = append(append([]any(nil), args...), cursor.IntVal)
			}
		}
		ranges = append(ranges, browseRange{where, args})
	}
	return ranges
}

func (s *Service) browseReleased(ctx context.Context, plan browseQueryPlan, cursor browseCursor, desc bool, limit int) ([]core.KindItem, error) {
	return s.browseRanges(ctx, plan, releaseBrowseRanges(plan, cursor, desc), browseOrderBy("released", desc), limit)
}

// Numeric pages keep undated items last in both directions, matching the
// release-range cursor order. Only the database reads past skipped ranks.
func (s *Service) browseReleasedOffset(ctx context.Context, plan browseQueryPlan, desc bool, limit, offset int) ([]core.KindItem, error) {
	isPG := store.DialectOf(s.db) == store.Postgres
	from, alias, cols := "plugin_items i", "i", prefixedItemCols("i.")
	where, args := plan.fullWhereAndArgs()
	if plan.collectionID > 0 {
		alias = "r"
		cols = collectionProjectedCols(cols)
		from = collectionIndexSource(isPG, browseOrderBy("released", desc))
		scope, bind := collectionPredicate(plan.collectionID, plan.libraryID)
		where, args = scope+" AND "+plan.baseWhere, append(bind, plan.baseArgs...)
	}
	query := "SELECT " + cols + " FROM " + from + " WHERE " + where +
		" ORDER BY " + core.ReleaseDateOrderSQL(alias+".released", desc) + "," + alias + ".item_ref ASC LIMIT ? OFFSET ?"
	return s.queryItems(ctx, query, append(args, limit, offset), false)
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
	// Root and child shelves can seek within their own parent scope even
	// when another level accounts for most of the library's dated items.
	store.RegisterAfter("pluginitems_release_browse", "pluginitems")
	store.Register("pluginitems_release_browse", 1, "SELECT 1;")
	store.RegisterDialect("pluginitems_release_browse", 1, store.Postgres, `
CREATE INDEX plugin_items_parent_released_asc ON plugin_items(library_id,parent_ref,released,item_ref);
CREATE INDEX plugin_items_parent_released_desc ON plugin_items(library_id,parent_ref,released DESC,item_ref);`)
	store.Register("pluginitems", 52, `
CREATE INDEX IF NOT EXISTS plugin_items_released_ascending ON plugin_items(library_id,released ASC,item_ref ASC);
CREATE INDEX IF NOT EXISTS plugin_collection_rating_released_desc ON plugin_collection_items(collection_id,library_id,rating_level,released DESC,item_ref ASC) WHERE live=1;
CREATE INDEX IF NOT EXISTS plugin_collection_score_released_desc ON plugin_collection_items(collection_id,library_id,score_band,released DESC,item_ref ASC) WHERE live=1;`)
}
