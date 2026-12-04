package pluginitems

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type indexedBrowseSort struct {
	name   string
	key    string
	column string
	index  string
}

func (s *Service) resolveIndexedBrowseSort(ctx context.Context, lib core.LibraryID, name string) (indexedBrowseSort, error) {
	rec, err := s.GetKindByLibrary(ctx, lib)
	if err != nil {
		return indexedBrowseSort{}, err
	}
	key := strings.TrimPrefix(name, "field:")
	if field, ok := rec.Decl.IndexedSortField(key); ok {
		if field.Type == "float" {
			return indexedBrowseSort{name, key, "v_real", "plugin_item_fields_lookup_real"}, nil
		}
		return indexedBrowseSort{name, key, "v_int", "plugin_item_fields_lookup_int"}, nil
	}
	return indexedBrowseSort{}, fmt.Errorf("sort: %w %q", ErrInvalidBrowseField, key)
}

// fieldSortPageSQL drives from the field index for general library browsing,
// or from a known narrow facet or parent when there are few candidate items.
func fieldSortPageSQL(isPG bool, plan browseQueryPlan, field indexedBrowseSort, cur browseCursor, parentRef string, useDriver, desc bool, limit int) (string, []any) {
	cols := prefixedItemCols("i.")
	value := "f." + field.column
	dir, op := "ASC", ">"
	if desc {
		dir, op = "DESC", "<"
	}
	// Both parts use the same direction so a backward scan can seek past a
	// cursor even when hundreds of thousands of rows share its value.
	order := " ORDER BY " + value + " " + dir + ", f.item_ref " + dir + " LIMIT ?"
	fieldWhere := "f.field = ? AND f.v_text = ''"
	if !isPG && field.column == "v_int" {
		// Spell out the partial-index predicate for SQLite's implication rules.
		fieldWhere += " AND (f.v_text = '' OR f.v_int <> 0)"
	}
	fieldArgs := []any{field.key}
	if cur.ItemRef != "" {
		fieldWhere += " AND (" + value + ", f.item_ref) " + op + " (?, ?)"
		var val any = cur.IntVal
		if field.column == "v_real" {
			val = cur.FloatVal
		}
		fieldArgs = append(fieldArgs, val, cur.ItemRef)
	}

	if useDriver || parentRef != "" {
		itemWhere, itemArgs := plan.baseWhere, plan.baseArgs
		prefix, from := "", "plugin_items i"
		var args []any
		if useDriver {
			prefix = "WITH _drv AS MATERIALIZED (" + plan.driver.cteSQL + ") "
			args = append(args, plan.driver.cteArgs...)
			itemWhere = "i.item_ref = _d.item_ref AND " + itemWhere
			from = "_drv _d CROSS JOIN plugin_items i"
			if isPG {
				from = "_drv _d CROSS JOIN LATERAL (SELECT " + cols +
					" FROM plugin_items i WHERE " + itemWhere + " LIMIT 1) i"
			}
		}
		if isPG {
			// Fence both item and field lookups so a narrow candidate set
			// cannot turn into a hash join over the whole numeric field.
			if !useDriver {
				from = "(SELECT " + cols + " FROM plugin_items i WHERE " + itemWhere + ") i"
			}
			query := prefix + "SELECT " + cols + ", " + value + " FROM " + from +
				" CROSS JOIN LATERAL (SELECT f.item_ref, " + value + " FROM plugin_item_fields f" +
				" WHERE f.item_ref = i.item_ref AND " + fieldWhere + " LIMIT 1) f" + order
			args = append(args, itemArgs...)
			args = append(args, fieldArgs...)
			return query, append(args, limit)
		}
		args = append(args, itemArgs...)
		args = append(args, fieldArgs...)
		args = append(args, limit)
		return prefix + "SELECT " + cols + ", " + value + " FROM " + from +
			" CROSS JOIN plugin_item_fields f WHERE " + itemWhere +
			" AND f.item_ref = i.item_ref AND " + fieldWhere + order, args
	}

	where, itemArgs := plan.fullWhereAndArgs()
	from := "plugin_item_fields f INDEXED BY " + field.index + " CROSS JOIN plugin_items i"
	args := append([]any(nil), fieldArgs...)
	args = append(args, itemArgs...)
	if isPG {
		// The lateral probe preserves the ordered field scan and prevents a
		// hash join that would consume the full field before applying LIMIT.
		from = "plugin_item_fields f CROSS JOIN LATERAL (SELECT " + cols +
			" FROM plugin_items i WHERE i.item_ref = f.item_ref AND " + where + " LIMIT 1) i"
		args = append(append([]any(nil), itemArgs...), fieldArgs...)
	} else {
		fieldWhere += " AND i.item_ref = f.item_ref AND " + where
	}
	return "SELECT " + cols + ", " + value + " FROM " + from + " WHERE " + fieldWhere + order, append(args, limit)
}

func (s *Service) browseIndexedField(ctx context.Context, q BrowseQuery, plan browseQueryPlan, tally browseTallyInfo, field indexedBrowseSort, cur browseCursor, hasFacets bool, parentRef, level string, desc bool, limit int) (BrowsePage, error) {
	isPG := store.DialectOf(s.db) == store.Postgres
	items := make([]core.KindItem, 0)
	var cursors []browseCursor
	wantMissing, filterPresence := q.Empty[field.key]
	includeMissing := !filterPresence || wantMissing
	includeValued := !filterPresence || !wantMissing
	if parentRef == "" && !filterPresence {
		counts, complete, err := s.browsePresenceCounts(ctx, q, level, []string{field.key})
		if err != nil {
			return BrowsePage{}, err
		}
		if complete {
			present := counts[field.key].n - counts[field.key].textN
			includeMissing = present < counts[""].n
			includeValued = present > 0
		}
	}
	// Use the facet driver only with a bounded, selective tally. Untallied
	// numeric buckets may hold nearly the entire library.
	useDriver := plan.driver != nil && plan.driver.estCount >= 0 &&
		plan.driver.estCount <= 20_000 && plan.driver.estCount <= max(limit, tally.libTotal/8)
	if cur.Phase == 0 && includeValued {
		query, args := fieldSortPageSQL(isPG, plan, field, cur, parentRef, useDriver, desc, limit+1)
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return BrowsePage{}, err
		}
		defer rows.Close()
		for rows.Next() {
			next := browseCursor{Sort: field.name, Desc: desc}
			var dest any = &next.IntVal
			if field.column == "v_real" {
				dest = &next.FloatVal
			}
			item, _, _, err := scanItemRowExtra(rows, dest)
			if err != nil {
				return BrowsePage{}, err
			}
			next.ItemRef = string(item.Ref)
			items = append(items, item)
			cursors = append(cursors, next)
		}
		if err := rows.Err(); err != nil {
			return BrowsePage{}, err
		}
	}
	if len(items) <= limit && includeMissing {
		missingPlan := plan
		if !useDriver {
			missingPlan.baseWhere, missingPlan.baseArgs = plan.fullWhereAndArgs()
			missingPlan.driver = nil
		}
		where := missingPlan.baseWhere
		args := append([]any(nil), missingPlan.baseArgs...)
		if !wantMissing {
			// Keep the anti-probe correlated on PG so LIMIT can stop the title
			// walk without hashing the entire field.
			where += " AND NOT EXISTS (SELECT 1 FROM plugin_item_fields f WHERE f.item_ref = i.item_ref AND f.field = ? AND f.v_text = '' LIMIT 1 OFFSET 0)"
			args = append(args, field.key)
		}
		if cur.Phase == 1 && !cur.StartPhase {
			where += " AND (i.sort_title, i.item_ref) > (?, ?)"
			args = append(args, cur.StrVal, cur.ItemRef)
		}
		query, args := missingPlan.pageSQLAndArgs(isPG, prefixedItemCols("i."), where, args, "i.sort_title ASC, i.item_ref ASC", limit+1-len(items))
		tail, err := s.queryItems(ctx, query, args, false)
		if err != nil {
			return BrowsePage{}, err
		}
		items = append(items, tail...)
	}
	var next string
	if len(items) > limit {
		items = items[:limit]
		switch {
		case len(cursors) > limit:
			next = encodeBrowseCursor(cursors[limit-1])
		case len(cursors) == limit:
			next = encodeBrowseCursor(browseCursor{Sort: field.name, Desc: desc, Phase: 1, StartPhase: true})
		default:
			last := items[limit-1]
			next = encodeBrowseCursor(browseCursor{Sort: field.name, Desc: desc, Phase: 1, StrVal: last.SortTitle, ItemRef: string(last.Ref)})
		}
	}
	if len(items) > 0 {
		if err := s.hydrateArtSlice(ctx, items); err != nil {
			return BrowsePage{}, err
		}
	}
	total, exact, err := s.resolveBrowseTotal(ctx, q, plan, hasFacets, parentRef, tally, cur.Sort == "" && next == "", len(items))
	if err != nil {
		return BrowsePage{}, err
	}
	return BrowsePage{Items: items, Total: total, TotalExact: exact, NextCursor: next}, nil
}
