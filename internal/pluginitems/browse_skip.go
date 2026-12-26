package pluginitems

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// SkipBrowse returns the keyset cursor that follows the first n rows of the
// browse q describes. The database walks the ordering keys and returns at
// most two boundary rows. next is the cursor Browse would
// return after a page of n rows ("" when fewer than n+1 rows match, with
// skipped the number of rows found). ok is false, with no error, for the
// cases it leaves to Browse: last-viewed order and an undecodable cursor.
func (s *Service) SkipBrowse(ctx context.Context, q BrowseQuery, n int) (next string, skipped int, ok bool, err error) {
	return s.skipBrowse(ctx, q, n, skipPlanLimit(n))
}

// skipPlanLimit is the limit SkipBrowse plans for. Browse never plans for
// more than MaxBrowseLimit rows; planning a 5,000-row skip for 5,000 turns
// the sort-index plan off for any library under about 40,000 items, however
// dense the facet, and the driver plan that replaces it is several times
// slower on a dense one (TestSkipBrowsePlansForThePageLimit measures it).
// Capping at the same limit keeps the choice Browse would make for a full
// page, and still leaves the driver plan to facets where the skip reads most
// of the matches.
func skipPlanLimit(n int) int {
	return min(n, MaxBrowseLimit)
}

// skipBrowse is SkipBrowse with the page limit the plan is chosen for.
func (s *Service) skipBrowse(ctx context.Context, q BrowseQuery, n, planLimit int) (next string, skipped int, ok bool, err error) {
	if s == nil || s.db == nil {
		return "", 0, false, fmt.Errorf("pluginitems: nil service")
	}
	if q.LibraryID <= 0 {
		return "", 0, false, fmt.Errorf("pluginitems: library_id is required")
	}
	if n <= 0 {
		return "", 0, false, nil
	}
	col, kind, desc, defaultDesc := parseBrowseSort(q)
	if kind == "last_viewed" || q.MemberRefs != nil {
		return "", 0, false, nil
	}
	level := strings.TrimSpace(q.Level)
	parentRef := strings.TrimSpace(string(q.ParentRef))
	if err := checkFacetValueBound(q.AnyGroups, q.Facets, q.AllFacets, q.ExcludeFacets); err != nil {
		return "", 0, false, err
	}
	var parsed browseCursor
	hasCursor := strings.TrimSpace(q.Cursor) != ""
	if hasCursor {
		parsed, err = decodeBrowseCursor(q.Cursor)
		if err != nil {
			return "", 0, false, nil // Browse returns the error
		}
		if !parsed.matchesSort(col, desc, kind == "field") {
			return "", 0, false, nil
		}
	}
	if !q.ProjectedReleaseOldest.IsZero() || (q.OrderedLibrary && store.DialectOf(s.db) == store.Postgres) {
		var done func()
		ctx, done, err = s.beginCatalogueRead(ctx)
		if err != nil {
			return "", 0, false, err
		}
		defer done()
	}
	tally, err := s.browseTallyProbe(ctx, q, parentRef, level)
	if err != nil {
		return "", 0, false, err
	}
	if (tally.totalExact && tally.total == 0) || tally.knownEmpty {
		return "", 0, true, nil
	}
	if q.CollectionID > 0 && col != "released" && col != "updated_at" && col != "rating_key" {
		next, skipped, indexed, err := s.skipRankedCollection(ctx, q, col, kind, desc, parsed, n, tally, nil)
		if indexed || err != nil {
			return next, skipped, indexed, err
		}
	}
	if q.ReleaseFrom != nil {
		tally.totalExact = false
	}
	q.seek = true
	if kind == "field" {
		tally.emptyMatchFirst = nil
	}
	plan, err := s.buildBrowsePlan(ctx, q, parentRef, level, col, kind, desc, defaultDesc, planLimit, tally)
	if err != nil {
		return "", 0, false, err
	}
	if plan.empty {
		return "", 0, true, nil
	}
	restore := func() error { return nil }
	if q.OrderedLibrary {
		restore, err = s.preferLibraryOrder(ctx, plan)
		if err != nil {
			return "", 0, false, err
		}
		defer func() {
			if restoreErr := restore(); err == nil && restoreErr != nil {
				err = restoreErr
			}
		}()
	}
	if col == "released" {
		return s.skipReleased(ctx, plan, parsed, desc, n)
	}
	// When there is no stored histogram for these predicates, count
	// admission within the rank ranges. For a small indexed candidate
	// set it is cheaper to seek directly in that set.
	if q.CollectionID > 0 && col != "updated_at" && col != "rating_key" && (plan.collectionDriver == nil || plan.collectionDriver.estCount > 2*planLimit) {
		next, skipped, indexed, err := s.skipRankedCollection(ctx, q, col, kind, desc, parsed, n, tally, &plan)
		if indexed || err != nil {
			return next, skipped, indexed, err
		}
	}
	if kind == "field" {
		field, err := s.resolveIndexedBrowseSort(ctx, q.LibraryID, col)
		if err != nil {
			return "", 0, false, err
		}
		if q.CollectionID > 0 {
			return s.skipCollectionField(ctx, q, plan, field, parsed, desc, n)
		}
		return s.skipIndexedField(ctx, q, plan, field, parsed, desc, n)
	}

	pageWhere, args := plan.fullWhereAndArgs()
	if q.CollectionID > 0 {
		pageWhere, args = plan.baseWhere, plan.baseArgs
	}
	pageArgs := append([]any(nil), args...)
	if hasCursor {
		where, args := q.browseKeyset(col, kind, desc, parsed)
		pageWhere += where
		pageArgs = append(pageArgs, args...)
	}
	querySQL := browseBoundarySQL(col, desc, pageWhere)
	queryArgs := append(append([]any(nil), pageArgs...), n-1)
	if q.CollectionID > 0 || col == "seq" || q.OrderedLibrary && plan.driver == nil {
		// A cold numeric offset is relative to the filtered order. Use the
		// same indexed scope as Browse and read just its two boundary keys.
		isPG := store.DialectOf(s.db) == store.Postgres
		cols := "i.item_ref,i." + col
		if q.CollectionID > 0 {
			cols = "r.item_ref,r." + col
		}
		querySQL, queryArgs = plan.pageSQLAndArgs(isPG, cols, pageWhere, pageArgs, browseOrderBy(col, desc), 2, n-1)
	}
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, querySQL, queryArgs...)
	if err != nil {
		return "", 0, false, err
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", 0, false, err
		}
		rows.Close()
		if err := restore(); err != nil {
			return "", 0, false, err
		}
		// The offset was past the end. The caller needs the exact number
		// of rows between its starting cursor and the end.
		if !hasCursor && tally.totalExact {
			return "", tally.total, true, nil
		}
		var total int
		countSQL := "SELECT COUNT(*) FROM plugin_items i WHERE " + pageWhere
		if q.CollectionID > 0 && col != "rating_key" && q.TitleFilter == nil {
			// A policy-filtered EOF has no cheap count. The collection
			// caller treats the returned position as an unknown total.
			return "", 0, true, nil
		}
		if q.CollectionID > 0 {
			where, scopeArgs := collectionPredicate(q.CollectionID, q.LibraryID)
			countSQL = "SELECT COUNT(*) FROM " + collectionIndexSource(store.DialectOf(s.db) == store.Postgres, "") + " WHERE " + where + " AND " + pageWhere
			pageArgs = append(scopeArgs, pageArgs...)
		}
		err := s.catalogueReader(ctx).QueryRowContext(ctx, countSQL, pageArgs...).Scan(&total)
		return "", total, err == nil, err
	}
	var ref string
	var value browseSortValue
	var dest any = &value.Float
	switch kind {
	case "str":
		dest = &value.Str
	case "int":
		dest = &value.Int
	}
	if err := rows.Scan(&ref, dest); err != nil {
		return "", 0, false, err
	}
	if !rows.Next() {
		err := rows.Err()
		return "", n, err == nil, err
	}
	return encodeBrowseCursor(newBrowseCursor(col, desc, ref, value)), n, true, nil
}

func browseBoundarySQL(col string, desc bool, where string) string {
	return "SELECT i.item_ref, i." + col + " FROM plugin_items i WHERE " + where +
		" ORDER BY " + browseOrderBy(col, desc) + " LIMIT 2 OFFSET ?"
}

// skipIndexedField follows Browse's valued and missing phases, but selects
// the boundary keys in SQL. Numeric fields order ties in the same direction;
// the missing phase always orders by title ascending.
func (s *Service) skipIndexedField(ctx context.Context, q BrowseQuery, plan browseQueryPlan, field indexedBrowseSort, cur browseCursor, desc bool, n int) (string, int, bool, error) {
	where, args := plan.fullWhereAndArgs()
	wantMissing, presenceFilter := q.Empty[field.key]
	includeMissing := !presenceFilter || wantMissing
	skipped := 0
	if cur.Phase == 0 && (!presenceFilter || !wantMissing) {
		keyType, column := "int", "f."+field.column
		if field.column == "v_real" {
			keyType = "float"
		}
		dir, op := "ASC", ">"
		if desc {
			dir, op = "DESC", "<"
		}
		isPG := store.DialectOf(s.db) == store.Postgres
		from := "plugin_item_fields f"
		if !isPG {
			from += " INDEXED BY " + field.index
		}
		fieldWhere := "f.field = ? AND f.v_text = ''"
		fieldArgs := []any{field.key}
		if !isPG && field.column == "v_int" {
			fieldWhere += " AND (f.v_text = '' OR f.v_int <> 0)"
		}
		if cur.ItemRef != "" {
			var value any = cur.IntVal
			if keyType == "float" {
				value = cur.FloatVal
			}
			fieldWhere += " AND (" + column + ", f.item_ref) " + op + " (?, ?)"
			fieldArgs = append(fieldArgs, value, cur.ItemRef)
		}
		fieldWhere += " AND EXISTS (SELECT 1 FROM plugin_items i WHERE i.item_ref = f.item_ref AND " + where + " LIMIT 1 OFFSET 0)"
		fieldArgs = append(fieldArgs, args...)
		ref, value, count, more, err := s.seekBrowseKeys(ctx, from, fieldWhere, "f.item_ref", column,
			column+" "+dir+", f.item_ref "+dir, fieldArgs, keyType, n)
		if err != nil {
			return "", 0, false, err
		}
		if more {
			next := browseCursor{Sort: field.name, Desc: desc, ItemRef: ref, IntVal: value.Int, FloatVal: value.Float}
			return encodeBrowseCursor(next), n, true, nil
		}
		skipped = count
	}
	if !includeMissing {
		return "", skipped, true, nil
	}
	args = append([]any(nil), args...)
	if !wantMissing {
		where += " AND NOT EXISTS (SELECT 1 FROM plugin_item_fields f WHERE f.item_ref = i.item_ref AND f.field = ? AND f.v_text = '' LIMIT 1 OFFSET 0)"
		args = append(args, field.key)
	}
	if cur.Phase == 1 && !cur.StartPhase {
		where += " AND (i.sort_title, i.item_ref) > (?, ?)"
		args = append(args, cur.StrVal, cur.ItemRef)
	}
	if skipped == n {
		var exists bool
		if err := s.catalogueReader(ctx).QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM plugin_items i WHERE "+where+")", args...).Scan(&exists); err != nil {
			return "", 0, false, err
		}
		if exists {
			return encodeBrowseCursor(browseCursor{Sort: field.name, Desc: desc, Phase: 1, StartPhase: true}), n, true, nil
		}
		return "", n, true, nil
	}
	ref, value, count, more, err := s.seekBrowseKeys(ctx, "plugin_items i", where, "i.item_ref", "i.sort_title",
		browseOrderBy("sort_title", false), args, "str", n-skipped)
	if err != nil || !more {
		return "", skipped + count, err == nil, err
	}
	next := browseCursor{Sort: field.name, Desc: desc, Phase: 1, ItemRef: ref, StrVal: value.Str}
	return encodeBrowseCursor(next), n, true, nil
}

// seekBrowseKeys returns the last skipped key and whether there is a key
// after it. Asking past the end needs one scalar count for the exact total.
func (s *Service) seekBrowseKeys(ctx context.Context, from, where, refCol, valueCol, order string, args []any, kind string, n int) (string, browseSortValue, int, bool, error) {
	query := "SELECT " + refCol + ", " + valueCol + " FROM " + from + " WHERE " + where + " ORDER BY " + order + " LIMIT 2 OFFSET ?"
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, query, append(append([]any(nil), args...), n-1)...)
	var value browseSortValue
	if err != nil {
		return "", value, 0, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", value, 0, false, err
		}
		var count int
		err := s.catalogueReader(ctx).QueryRowContext(ctx, "SELECT COUNT(*) FROM "+from+" WHERE "+where, args...).Scan(&count)
		return "", value, count, false, err
	}
	var ref string
	var dest any = &value.Float
	switch kind {
	case "str":
		dest = &value.Str
	case "int":
		dest = &value.Int
	}
	if err := rows.Scan(&ref, dest); err != nil {
		return "", value, 0, false, err
	}
	more := rows.Next()
	return ref, value, n, more, rows.Err()
}
