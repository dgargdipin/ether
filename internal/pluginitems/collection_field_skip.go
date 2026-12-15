package pluginitems

import (
	"context"

	"github.com/braedonsaunders/ether/internal/store"
)

// skipCollectionField shares the two phases of browseIndexedField, but reads
// only references and ordering values. The caller hydrates the requested page.
func (s *Service) skipCollectionField(ctx context.Context, q BrowseQuery, plan browseQueryPlan, field indexedBrowseSort, cur browseCursor, desc bool, n int) (string, int, bool, error) {
	isPG := store.DialectOf(s.db) == store.Postgres
	wantMissing, presence := q.Empty[field.key]
	skipped := 0
	if cur.Phase == 0 && (!presence || !wantMissing) {
		query, args := fieldSortPageSQL(isPG, plan, field, cur, "", false, desc, 2, n-1)
		kind := "int"
		if field.column == "v_real" {
			kind = "float"
		}
		ref, value, count, more, err := s.collectionSkipBoundary(ctx, query, args, kind)
		if err != nil {
			return "", 0, false, err
		}
		if more {
			return encodeBrowseCursor(browseCursor{Sort: field.name, Desc: desc, ItemRef: ref, IntVal: value.Int, FloatVal: value.Float}), n, true, nil
		}
		if count == 0 {
			query, args = fieldSortPageSQL(isPG, plan, field, cur, "", false, desc, n, 0)
			if err = s.catalogueReader(ctx).QueryRowContext(ctx, "SELECT COUNT(*) FROM ("+query+") counted", args...).Scan(&skipped); err != nil {
				return "", 0, false, err
			}
		} else {
			skipped = n
		}
	}
	if presence && !wantMissing {
		return "", skipped, true, nil
	}
	where := plan.baseWhere
	args := append([]any(nil), plan.baseArgs...)
	if !wantMissing {
		where += " AND NOT EXISTS (SELECT 1 FROM plugin_collection_fields f WHERE f.collection_id=r.collection_id AND f.item_ref=r.item_ref AND f.field=?)"
		args = append(args, field.key)
	}
	plan.baseWhere, plan.baseArgs = where, args
	if cur.Phase == 1 && !cur.StartPhase {
		where += " AND (r.sort_title,r.item_ref)>(?,?)"
		args = append(args, cur.StrVal, cur.ItemRef)
	}
	order := browseOrderBy("sort_title", false)
	if skipped == n {
		query, args := plan.pageSQLAndArgs(isPG, "r.item_ref,r.sort_title", where, args, order, 1)
		_, _, count, _, err := s.collectionSkipBoundary(ctx, query, args, "str")
		if err != nil || count == 0 {
			return "", skipped, err == nil, err
		}
		return encodeBrowseCursor(browseCursor{Sort: field.name, Desc: desc, Phase: 1, StartPhase: true}), n, true, nil
	}
	query, pageArgs := plan.pageSQLAndArgs(isPG, "r.item_ref,r.sort_title", where, args, order, 2, n-skipped-1)
	ref, value, count, more, err := s.collectionSkipBoundary(ctx, query, pageArgs, "str")
	if err != nil {
		return "", 0, false, err
	}
	if more {
		return encodeBrowseCursor(browseCursor{Sort: field.name, Desc: desc, Phase: 1, ItemRef: ref, StrVal: value.Str}), n, true, nil
	}
	if count == 0 {
		query, pageArgs = plan.pageSQLAndArgs(isPG, "r.item_ref,r.sort_title", where, args, order, n-skipped)
		if err := s.catalogueReader(ctx).QueryRowContext(ctx, "SELECT COUNT(*) FROM ("+query+") counted", pageArgs...).Scan(&count); err != nil {
			return "", 0, false, err
		}
		return "", skipped + count, true, nil
	}
	return "", n, true, nil
}

func (s *Service) collectionSkipBoundary(ctx context.Context, query string, args []any, kind string) (string, browseSortValue, int, bool, error) {
	var val browseSortValue
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return "", val, 0, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return "", val, 0, false, rows.Err()
	}
	var ref string
	var dest any = &val.Float
	switch kind {
	case "str":
		dest = &val.Str
	case "int":
		dest = &val.Int
	}
	if err := rows.Scan(&ref, dest); err != nil {
		return "", val, 0, false, err
	}
	more := rows.Next()
	return ref, val, 1, more, rows.Err()
}
