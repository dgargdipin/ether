package pluginitems

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// browseLastViewed returns a keyset-paged slice of plugin items ordered by the
// requesting viewer's watch recency (state_watch.last_viewed_at > 0), followed
// by matching undated/unviewed items in sort_title order. Phase 0 drives from
// state_watch_last_viewed into plugin_items(seq), keeping queries bounded to
// the viewer's watch rows rather than walking the library.
func (s *Service) browseLastViewed(
	ctx context.Context,
	q BrowseQuery,
	plan browseQueryPlan,
	hasFacets bool,
	parentRef string,
	level string,
	tally browseTallyInfo,
	desc bool,
	limit int,
	offsets ...int,
) (BrowsePage, error) {
	offset := 0
	if len(offsets) > 0 {
		offset = max(0, offsets[0])
	}
	firstPage := offset == 0
	viewerID := plan.viewerID
	var cur browseCursor
	hasCursor := strings.TrimSpace(q.Cursor) != ""
	if hasCursor {
		var err error
		cur, err = decodeBrowseCursor(q.Cursor)
		if err != nil {
			return BrowsePage{}, err
		}
		if !cur.matchesSort("last_viewed_at", desc, true) {
			return BrowsePage{}, errInvalidPageCursor
		}
	}

	watchArgs := []any{viewerID, int64(q.LibraryID)}
	partHistory := ""
	if plan.collectionID > 0 {
		partHistory = `
		UNION ALL
		SELECT r.item_ref,w.last_viewed_at FROM state_watch w JOIN plugin_collection_items r
		  ON r.collection_id=? AND r.item_ref=CAST(w.rating_key AS TEXT) AND r.part_key=w.rating_key AND r.live=1
		WHERE w.user_id=? AND w.last_viewed_at>0`
		watchArgs = append(watchArgs, plan.collectionID, viewerID)
	}

	rolledCTE := rolledBrowseHistoryCTE(partHistory)

	if q.ViewerHistoryOnly && !hasCursor && offset == 0 {
		return s.browseViewerHistoryShelf(ctx, q, plan, watchArgs, rolledCTE, desc, limit)
	}

	var items []core.KindItem
	var viewedAts []int64
	phase0Count := 0

	// Phase 0: dated watch history from state_watch (including ancestor
	// rollups), bounded to this viewer and library. Because Phase 0 drives
	// from rolled watch rows, apply the full item predicate (including the
	// driver facet as correlated EXISTS when present).
	if viewerID > 0 && (!hasCursor || cur.Phase == 0) {
		fullWhere, fullArgs := plan.fullWhereAndArgs()
		if q.MemberRefs != nil {
			memberSQL, rawRefs := memberRefSource(store.DialectOf(s.db) == store.Postgres, q.MemberRefs)
			fullWhere += " AND i.item_ref IN (" + memberSQL + ")"
			fullArgs = append(append([]any(nil), fullArgs...), rawRefs)
		}
		var p0Where strings.Builder
		p0Args := make([]any, 0, len(fullArgs)+6)
		p0Args = append(p0Args, watchArgs...)
		cols, from, member, date := prefixedItemCols("i."), "rolled r CROSS JOIN plugin_items i", "i.item_ref", "r.last_viewed_at"
		if plan.collectionID > 0 {
			cols, member, date = collectionProjectedCols(cols), "r.item_ref", "history.last_viewed_at"
			from = collectionEntryJoin(store.DialectOf(s.db) == store.Postgres,
				"rolled history JOIN plugin_collection_items r ON r.collection_id=? AND r.item_ref=history.item_ref AND r.live=1")
			fullWhere, fullArgs = plan.baseWhere, plan.baseArgs
			p0Args = append(p0Args, plan.collectionID)
			p0Where.WriteString(fullWhere)
		} else {
			fmt.Fprintf(&p0Where, `i.item_ref = r.item_ref AND (%s)`, fullWhere)
		}
		p0Args = append(p0Args, fullArgs...)

		if hasCursor && !cur.StartPhase {
			op := ">"
			if desc {
				op = "<"
			}
			fmt.Fprintf(&p0Where, ` AND (%s %s= ? AND (%s %s ? OR %s > ?))`, date, op, date, op, member)
			p0Args = append(p0Args, cur.IntVal, cur.IntVal, cur.ItemRef)
		}

		dir := "ASC"
		if desc {
			dir = "DESC"
		}
		source := " FROM " + from + " WHERE " + p0Where.String()
		querySQL := rolledCTE + "SELECT " + cols + ", " + date + source +
			" ORDER BY " + date + " " + dir + ", " + member + " ASC LIMIT ? OFFSET ?"
		rows, err := s.catalogueReader(ctx).QueryContext(ctx, querySQL, append(append([]any(nil), p0Args...), limit+1, offset)...)
		if err != nil {
			return BrowsePage{}, err
		}
		for rows.Next() {
			var viewedAt int64
			it, _, _, scanErr := scanItemRowExtra(rows, &viewedAt)
			if scanErr != nil {
				rows.Close()
				return BrowsePage{}, scanErr
			}
			it.LastViewedSortAt = viewedAt
			items = append(items, it)
			viewedAts = append(viewedAts, viewedAt)
		}
		if err := rows.Close(); err != nil {
			return BrowsePage{}, err
		}
		if err := rows.Err(); err != nil {
			return BrowsePage{}, err
		}
		if offset > 0 {
			if len(items) > 0 {
				offset = 0
			} else {
				var dated int
				if err := s.catalogueReader(ctx).QueryRowContext(ctx, rolledCTE+"SELECT COUNT(*)"+source, p0Args...).Scan(&dated); err != nil {
					return BrowsePage{}, err
				}
				offset = max(0, offset-dated)
			}
		}

		if len(items) > limit {
			last := items[limit-1]
			lastViewed := viewedAts[limit-1]
			items = items[:limit]
			nextCursor := encodeBrowseCursor(browseCursor{
				Sort:    "last_viewed_at",
				Desc:    desc,
				Phase:   0,
				IntVal:  lastViewed,
				ItemRef: memberCursorRef(last),
			})
			if len(items) > 0 {
				if err := s.hydrateArtSlice(ctx, items); err != nil {
					return BrowsePage{}, err
				}
			}
			total, totalExact, err := s.resolveBrowseTotal(ctx, q, plan, hasFacets, parentRef, tally, false, len(items))
			if err != nil {
				return BrowsePage{}, err
			}
			return BrowsePage{Items: items, Total: total, TotalExact: totalExact, NextCursor: nextCursor}, nil
		}
		phase0Count = len(items)
	}

	// Phase 1: matching items without a dated watch row (or rolled-up child
	// history), in sort_title order. When TabPolicy/Policy requires viewer
	// history, baseWhere already restricts i.item_ref to watched/rolled items
	// so unviewed items never leak through.
	// When Phase 0 filled exactly limit items, need == 1 probes whether Phase 1
	// has any remaining rows without over-fetching.
	need := limit + 1 - len(items)
	if need > 0 {
		isPG := store.DialectOf(s.db) == store.Postgres
		cols := prefixedItemCols("i.")
		p1Where := plan.baseWhere
		p1ItemArgs := append([]any(nil), plan.baseArgs...)
		if viewerID > 0 {
			member := "i.item_ref"
			if plan.collectionID > 0 {
				member = "r.item_ref"
			}
			p1Where += ` AND NOT EXISTS (SELECT 1 FROM rolled _r WHERE _r.item_ref = ` + member + `)`
		}
		if hasCursor && cur.Phase == 1 && !cur.StartPhase {
			if q.CollectionID > 0 {
				p1Where += " AND (r.sort_title, r.item_ref) > (?, ?)"
				p1ItemArgs = append(p1ItemArgs, cur.StrVal, cur.ItemRef)
			} else {
				p1Where += ` AND (i.sort_title >= ? AND (i.sort_title > ? OR i.item_ref > ?))`
				p1ItemArgs = append(p1ItemArgs, cur.StrVal, cur.StrVal, cur.ItemRef)
			}
		}

		var querySQL string
		var p1Args []any
		switch {
		case viewerID > 0 && plan.collectionID > 0:
			querySQL, p1Args = plan.pageSQLAndArgs(isPG, cols, p1Where, p1ItemArgs, "i.sort_title ASC, i.item_ref ASC", need, offset)
			querySQL = rolledCTE + querySQL
			p1Args = append(append([]any(nil), watchArgs...), p1Args...)
		case viewerID > 0 && plan.driver != nil:
			p1Args = make([]any, 0, 2+len(plan.driver.cteArgs)+len(p1ItemArgs)+1)
			p1Args = append(p1Args, viewerID, int64(q.LibraryID))
			p1Args = append(p1Args, plan.driver.cteArgs...)
			p1Args = append(p1Args, p1ItemArgs...)
			p1Args = append(p1Args, need)
			baseCTE := strings.TrimRight(rolledCTE, "\n")
			if isPG {
				querySQL = baseCTE + `,
_drv AS MATERIALIZED (
	` + plan.driver.cteSQL + `
)
SELECT ` + cols + `
FROM _drv _d
CROSS JOIN LATERAL (
	SELECT ` + cols + `
	FROM plugin_items i
	WHERE i.item_ref = _d.item_ref AND ` + p1Where + `
	LIMIT 1
) i
ORDER BY i.sort_title ASC, i.item_ref ASC
LIMIT ?`
			} else {
				querySQL = baseCTE + `,
_drv(item_ref) AS (
	` + plan.driver.cteSQL + `
)
SELECT ` + cols + `
FROM _drv _d
CROSS JOIN ` + plan.sqliteItemSource() + `
WHERE i.item_ref = _d.item_ref AND ` + p1Where + `
ORDER BY i.sort_title ASC, i.item_ref ASC
LIMIT ?`
			}
		case viewerID > 0:
			p1Args = make([]any, 0, 2+len(p1ItemArgs)+1)
			p1Args = append(p1Args, viewerID, int64(q.LibraryID))
			p1Args = append(p1Args, p1ItemArgs...)
			p1Args = append(p1Args, need)
			if plan.matchSort != "" {
				querySQL = plan.matchFirstPageSQL(strings.TrimRight(rolledCTE, "\n")+",\n", cols, p1Where, "i.sort_title ASC, i.item_ref ASC")
				break
			}
			querySQL = rolledCTE + `SELECT ` + cols + `
FROM plugin_items i
WHERE ` + p1Where + `
ORDER BY i.sort_title ASC, i.item_ref ASC
LIMIT ?`
		default:
			querySQL, p1Args = plan.pageSQLAndArgs(isPG, cols, p1Where, p1ItemArgs, "i.sort_title ASC, i.item_ref ASC", need, offset)
		}

		tail, err := s.queryItems(ctx, querySQL, p1Args, false)
		if err != nil {
			return BrowsePage{}, err
		}
		items = append(items, tail...)
	}

	var nextCursor string
	if len(items) > limit {
		items = items[:limit]
		if phase0Count == limit {
			nextCursor = encodeBrowseCursor(browseCursor{
				Sort:       "last_viewed_at",
				Desc:       desc,
				Phase:      1,
				StartPhase: true,
			})
		} else {
			last := items[limit-1]
			nextCursor = encodeBrowseCursor(browseCursor{
				Sort:    "last_viewed_at",
				Desc:    desc,
				Phase:   1,
				StrVal:  last.SortTitle,
				ItemRef: memberCursorRef(last),
			})
		}
	}

	if len(items) > 0 {
		if err := s.hydrateArtSlice(ctx, items); err != nil {
			return BrowsePage{}, err
		}
	}
	if items == nil {
		items = []core.KindItem{}
	}
	total, totalExact, err := s.resolveBrowseTotal(ctx, q, plan, hasFacets, parentRef, tally, firstPage && !hasCursor && nextCursor == "", len(items))
	if err != nil {
		return BrowsePage{}, err
	}
	return BrowsePage{
		Items:      items,
		Total:      total,
		TotalExact: totalExact,
		NextCursor: nextCursor,
	}, nil
}

// A recent shelf whose policy requires activity has no unplayed tail.
// Include legacy rows with progress or play counts but no recording date.
func (s *Service) browseViewerHistoryShelf(ctx context.Context, q BrowseQuery, plan browseQueryPlan, watchArgs []any, rolled string, desc bool, limit int) (BrowsePage, error) {
	if plan.viewerID <= 0 {
		return BrowsePage{}, nil
	}
	rolled = strings.NewReplacer(
		"w.user_id = ? AND w.last_viewed_at > 0", "w.user_id = ? AND (w.last_viewed_at > 0 OR w.view_count > 0 OR w.view_offset_ns > 0)",
		"w.user_id=? AND w.last_viewed_at>0", "w.user_id=? AND (w.last_viewed_at>0 OR w.view_count>0 OR w.view_offset_ns>0)",
	).Replace(rolled)
	cols := prefixedItemCols("i.")
	from := "rolled h CROSS JOIN plugin_items i"
	where, args := plan.fullWhereAndArgs()
	where = "i.item_ref=h.item_ref AND (" + where + ")"
	member, title := "i.item_ref", "i.sort_title"
	if q.CollectionID > 0 {
		from = collectionEntryJoin(store.DialectOf(s.db) == store.Postgres,
			"rolled h JOIN plugin_collection_items r ON r.collection_id=? AND r.item_ref=h.item_ref AND r.live=1")
		cols, where, args = collectionProjectedCols(cols), plan.baseWhere, plan.baseArgs
		watchArgs = append(watchArgs, q.CollectionID)
		member, title = "r.item_ref", "r.sort_title"
	}
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	query := rolled + "SELECT " + cols + ",h.last_viewed_at FROM " + from + " WHERE " + where +
		" ORDER BY CASE WHEN h.last_viewed_at>0 THEN 0 ELSE 1 END,h.last_viewed_at " + dir +
		",CASE WHEN h.last_viewed_at=0 THEN " + title + " END," + member + " LIMIT ?"
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, query, append(append(watchArgs, args...), limit)...)
	if err != nil {
		return BrowsePage{}, err
	}
	defer rows.Close()
	var items []core.KindItem
	for rows.Next() {
		var viewedAt int64
		item, _, _, err := scanItemRowExtra(rows, &viewedAt)
		if err != nil {
			return BrowsePage{}, err
		}
		item.LastViewedSortAt = viewedAt
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return BrowsePage{}, err
	}
	if err := rows.Close(); err != nil {
		return BrowsePage{}, err
	}
	if err := s.hydrateArtSlice(ctx, items); err != nil {
		return BrowsePage{}, err
	}
	return BrowsePage{Items: items, Total: len(items)}, nil
}

func rolledBrowseHistoryCTE(partHistory string) string {
	keyBase := core.PluginKeyOffset
	keyEnd := core.PluginKeyOffset + core.PluginKeyMaxSeq
	// Rolled watch history CTE: drives strictly from state_watch for this
	// viewer, joins plugin_items by seq for this library, and rolls each
	// watched item's last_viewed_at up to its ancestor containers (up to the
	// 5-level hierarchy) taking MAX(last_viewed_at) per item_ref.
	return fmt.Sprintf(`WITH viewer_watch AS (
	SELECT p0.item_ref AS r0,
	       p0.parent_ref AS r1,
	       COALESCE(p1.parent_ref, '') AS r2,
	       COALESCE(p2.parent_ref, '') AS r3,
	       COALESCE(p3.parent_ref, '') AS r4,
	       w.last_viewed_at AS last_viewed_at
	FROM state_watch w
	JOIN plugin_items p0 ON p0.seq = w.rating_key - %d
	LEFT JOIN plugin_items p1 ON p0.parent_ref <> '' AND p1.item_ref = p0.parent_ref
	LEFT JOIN plugin_items p2 ON p1.parent_ref IS NOT NULL AND p1.parent_ref <> '' AND p2.item_ref = p1.parent_ref
	LEFT JOIN plugin_items p3 ON p2.parent_ref IS NOT NULL AND p2.parent_ref <> '' AND p3.item_ref = p2.parent_ref
	WHERE w.user_id = ? AND w.last_viewed_at > 0 AND w.rating_key > %d AND w.rating_key < %d AND p0.library_id = ?
),
rolled AS (
	SELECT item_ref, MAX(last_viewed_at) AS last_viewed_at
	FROM (
		SELECT r0 AS item_ref, last_viewed_at FROM viewer_watch
		UNION ALL
		SELECT r1 AS item_ref, last_viewed_at FROM viewer_watch WHERE r1 <> ''
		UNION ALL
		SELECT r2 AS item_ref, last_viewed_at FROM viewer_watch WHERE r2 <> ''
		UNION ALL
		SELECT r3 AS item_ref, last_viewed_at FROM viewer_watch WHERE r3 <> ''
		UNION ALL
		SELECT r4 AS item_ref, last_viewed_at FROM viewer_watch WHERE r4 <> ''%s
	) u
	GROUP BY item_ref
)
`, keyBase, keyBase, keyEnd, partHistory)

}

// LoadItemHistory fills the same history keys as the indexed browse, including
// watch activity rolled up from descendants.
func (s *Service) LoadItemHistory(ctx context.Context, libraryID core.LibraryID, viewer int64, items []core.KindItem) error {
	if viewer <= 0 || len(items) == 0 {
		return nil
	}
	refs := make([]core.ItemRef, 0, len(items))
	for _, item := range items {
		refs = append(refs, item.Ref)
	}
	memberSQL, encoded := memberRefSource(store.DialectOf(s.db) == store.Postgres, refs)
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, rolledBrowseHistoryCTE("")+
		"SELECT item_ref, last_viewed_at FROM rolled WHERE item_ref IN ("+memberSQL+")", viewer, int64(libraryID), encoded)
	if err != nil {
		return err
	}
	defer rows.Close()
	var history = make(map[core.ItemRef]int64, len(items))
	for rows.Next() {
		var ref core.ItemRef
		var seen int64
		if err := rows.Scan(&ref, &seen); err != nil {
			return err
		}
		history[ref] = seen
	}
	for i := range items {
		items[i].LastViewedSortAt = history[items[i].Ref]
	}
	return rows.Err()
}

// LoadTitleHistory fills direct watch keys for assembled parts, which have
// their own rating keys and no stored children to roll up.
func (s *Service) LoadTitleHistory(ctx context.Context, viewer int64, titles []core.Title) error {
	if viewer <= 0 {
		return nil
	}
	const chunkSize = 200
	for start := 0; start < len(titles); start += chunkSize {
		chunk := titles[start:min(start+chunkSize, len(titles))]
		args := make([]any, 1, len(chunk)+1)
		args[0] = viewer
		positions := make(map[core.RatingKey][]int, len(chunk))
		for i, title := range chunk {
			args = append(args, int64(title.Key))
			positions[title.Key] = append(positions[title.Key], i)
			chunk[i].LastViewedSortAt = 0
		}
		rows, err := s.catalogueReader(ctx).QueryContext(ctx, "SELECT rating_key, last_viewed_at FROM state_watch WHERE user_id = ? AND last_viewed_at > 0 AND rating_key IN ("+store.Placeholders(len(chunk))+")", args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var key core.RatingKey
			var seen int64
			if err := rows.Scan(&key, &seen); err != nil {
				rows.Close()
				return err
			}
			for _, i := range positions[key] {
				chunk[i].LastViewedSortAt = seen
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
