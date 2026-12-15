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
func fieldSortPageSQL(isPG bool, plan browseQueryPlan, field indexedBrowseSort, cur browseCursor, parentRef string, useDriver, desc bool, limit int, boundaryOffset ...int) (string, []any) {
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
	if plan.collectionID > 0 {
		fieldWhere = "f.field = ?"
	} else if !isPG && field.column == "v_int" {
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

	if plan.collectionID > 0 {
		projection := collectionProjectedCols(cols)
		var offset int
		if len(boundaryOffset) > 0 {
			projection = "f.item_ref"
			offset = boundaryOffset[0]
		}
		finish := func(sql string, args []any) (string, []any) {
			if offset > 0 {
				return sql + " OFFSET ?", append(args, offset)
			}
			return sql, args
		}
		if plan.collectionDriver != nil {
			if isPG {
				return postgresCollectionFacetFieldPage(plan, field, projection, fieldWhere, fieldArgs, dir, limit, offset, len(boundaryOffset) > 0)
			}
			from := collectionFacetEntries(false, plan.collectionDriver.cteSQL)
			fields := " CROSS JOIN plugin_collection_fields f ON f.collection_id=r.collection_id AND f.item_ref=r.item_ref"
			where := "r.live=1 AND " + fieldWhere + " AND " + plan.baseWhere
			args := append(append([]any(nil), plan.collectionDriver.cteArgs...), plan.collectionID)
			args = append(args, fieldArgs...)
			args = append(args, plan.baseArgs...)
			return finish("SELECT "+projection+", "+value+" FROM "+from+fields+" WHERE "+where+order, append(args, limit))
		}
		from := "plugin_collection_fields f"
		if !isPG {
			index := "plugin_collection_field_int"
			if field.column == "v_real" {
				index = "plugin_collection_field_real"
			}
			from += " INDEXED BY " + index
		}
		if isPG {
			from += " CROSS JOIN LATERAL (SELECT * FROM plugin_items WHERE item_ref=f.item_ref LIMIT 1) i"
		} else {
			from += " CROSS JOIN plugin_items i INDEXED BY sqlite_autoindex_plugin_items_1 ON i.item_ref=f.item_ref"
		}
		join := " JOIN plugin_collection_items r ON r.collection_id=f.collection_id AND r.item_ref=f.item_ref"
		where := "f.collection_id=? AND f.library_id=? AND r.live=1 AND " + fieldWhere + " AND " + plan.baseWhere
		args := append([]any{plan.collectionID, int64(plan.libraryID)}, fieldArgs...)
		args = append(args, plan.baseArgs...)
		if plan.ratingCap > 0 || (plan.scoreFloor > 0 && plan.scoreFloor <= 10) {
			bandColumn, indexPrefix, first, last := "rating_level", "band", 1, plan.ratingCap
			if plan.scoreFloor > 0 && plan.scoreFloor <= 10 {
				bandColumn, indexPrefix, first, last = "score_band", "score", plan.scoreFloor, 10
			}
			if !isPG {
				from = strings.Replace(from, "plugin_collection_field_int", "plugin_collection_field_"+indexPrefix+"_int", 1)
				from = strings.Replace(from, "plugin_collection_field_real", "plugin_collection_field_"+indexPrefix+"_real", 1)
			}
			var arms []string
			var mergedArgs []any
			for band := first; band <= last; band++ {
				arms = append(arms, "SELECT * FROM (SELECT "+projection+", "+value+" AS order_value FROM "+from+join+
					" WHERE "+where+" AND f."+bandColumn+"=?"+order+") band")
				mergedArgs = append(mergedArgs, args...)
				mergedArgs = append(mergedArgs, band, limit+offset)
			}
			return finish("SELECT * FROM ("+strings.Join(arms, " UNION ALL ")+") merged ORDER BY order_value "+dir+",item_ref "+dir+" LIMIT ?", append(mergedArgs, limit))
		}
		return finish("SELECT "+projection+", "+value+" FROM "+from+join+" WHERE "+where+order, append(args, limit))
	}

	if useDriver || parentRef != "" {
		itemWhere, itemArgs := plan.baseWhere, plan.baseArgs
		prefix, from := "", "plugin_items i"
		var args []any
		if useDriver {
			prefix = "WITH _drv AS MATERIALIZED (" + plan.driver.cteSQL + ") "
			args = append(args, plan.driver.cteArgs...)
			itemWhere = "i.item_ref = _d.item_ref AND " + itemWhere
			from = "_drv _d CROSS JOIN " + plan.sqliteItemSource()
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

// Sort narrow keys first so admission can stop once it has a page. The
// OFFSET 0 fences keep the ordered stream and the per-key visibility
// probes intact on PostgreSQL. Hydrate only the admitted page.
func postgresCollectionFacetFieldPage(plan browseQueryPlan, field indexedBrowseSort, projection, fieldWhere string, fieldArgs []any, dir string, limit, offset int, keysOnly bool) (string, []any) {
	value := "f." + field.column
	order := " ORDER BY " + value + " " + dir + ", f.item_ref " + dir
	sorted := "SELECT f.item_ref, " + value + " FROM (" + plan.collectionDriver.cteSQL + ") facet" +
		" CROSS JOIN LATERAL (SELECT f.item_ref, " + value + " FROM plugin_collection_fields f" +
		" WHERE f.collection_id=? AND f.item_ref=facet.item_ref AND " + fieldWhere + " OFFSET 0) f" + order + " OFFSET 0"
	from := collectionEntryJoin(true, "plugin_collection_items r")
	page := "SELECT f.item_ref, " + value + " FROM (" + sorted + ") f WHERE EXISTS (SELECT 1 FROM " + from +
		" WHERE r.collection_id=? AND r.item_ref=f.item_ref AND r.live=1 AND " + plan.baseWhere + " LIMIT 1 OFFSET 0)" +
		order + " LIMIT ? OFFSET ?"
	args := append(append([]any(nil), plan.collectionDriver.cteArgs...), plan.collectionID)
	args = append(args, fieldArgs...)
	args = append(args, plan.collectionID)
	args = append(args, plan.baseArgs...)
	args = append(args, limit, offset)
	if keysOnly {
		return page, args
	}
	from = collectionEntryJoin(true, "page f CROSS JOIN LATERAL (SELECT * FROM plugin_collection_items WHERE collection_id=? AND item_ref=f.item_ref LIMIT 1) r")
	return "WITH page AS MATERIALIZED (" + page + ") SELECT " + projection + ", " + value + " FROM " + from + order,
		append(args, plan.collectionID)
}

func (s *Service) browseIndexedField(ctx context.Context, q BrowseQuery, plan browseQueryPlan, tally browseTallyInfo, field indexedBrowseSort, cur browseCursor, hasFacets bool, parentRef, level string, desc bool, limit int) (BrowsePage, error) {
	isPG := store.DialectOf(s.db) == store.Postgres
	items := make([]core.KindItem, 0)
	var cursors []browseCursor
	wantMissing, filterPresence := q.Empty[field.key]
	includeMissing := !filterPresence || wantMissing
	includeValued := !filterPresence || !wantMissing
	if parentRef == "" && !filterPresence && q.MemberRefs == nil && q.CollectionID == 0 {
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
	useDriver := plan.driver != nil && (plan.driver.memberRefs || plan.driver.estCount >= 0 &&
		plan.driver.estCount <= 20_000 && plan.driver.estCount <= max(limit, tally.libTotal/8))
	if cur.Phase == 0 && includeValued {
		query, args := fieldSortPageSQL(isPG, plan, field, cur, parentRef, useDriver, desc, limit+1)
		rows, err := s.catalogueReader(ctx).QueryContext(ctx, query, args...)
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
			next.ItemRef = memberCursorRef(item)
			items = append(items, item)
			cursors = append(cursors, next)
		}
		if err := rows.Err(); err != nil {
			return BrowsePage{}, err
		}
	}
	if len(items) <= limit && includeMissing {
		missingPlan := plan
		if !useDriver && plan.collectionID == 0 {
			missingPlan.baseWhere, missingPlan.baseArgs = plan.fullWhereAndArgs()
			missingPlan.driver = nil
		}
		where := missingPlan.baseWhere
		args := append([]any(nil), missingPlan.baseArgs...)
		if !wantMissing {
			// Keep the anti-probe correlated on PG so LIMIT can stop the title
			// walk without hashing the entire field.
			if q.CollectionID > 0 {
				where += " AND (r.part_key>0 OR NOT EXISTS (SELECT 1 FROM plugin_collection_fields f WHERE f.collection_id=r.collection_id AND f.item_ref=r.item_ref AND f.field=?))"
				// Apply to both the cursor and the scope predicate.
				missingPlan.baseWhere = where
			} else {
				where += " AND NOT EXISTS (SELECT 1 FROM plugin_item_fields f WHERE f.item_ref = i.item_ref AND f.field = ? AND f.v_text = '' LIMIT 1 OFFSET 0)"
			}
			args = append(args, field.key)
			if q.CollectionID > 0 {
				missingPlan.baseArgs = args
			}
		}
		if cur.Phase == 1 && !cur.StartPhase {
			if q.CollectionID > 0 {
				where += " AND (r.sort_title, r.item_ref) > (?, ?)"
			} else {
				where += " AND (i.sort_title, i.item_ref) > (?, ?)"
			}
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
			next = encodeBrowseCursor(browseCursor{Sort: field.name, Desc: desc, Phase: 1, StrVal: last.SortTitle, ItemRef: memberCursorRef(last)})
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
