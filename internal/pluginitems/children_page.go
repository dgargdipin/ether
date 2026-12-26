package pluginitems

import (
	"context"

	"github.com/braedonsaunders/ether/internal/store"
)

// DescendantPage reads the stored hierarchy through its parent index. The
// count uses the same admission as the page without sorting or loading titles.
func (s *Service) DescendantPage(ctx context.Context, q BrowseQuery, mediaLevels, containers []string, maxDepth int, tracks bool) (BrowsePage, error) {
	ctx, done, err := s.beginCatalogueRead(ctx)
	if err != nil {
		return BrowsePage{}, err
	}
	defer done()
	branch := BrowseQuery{LibraryID: q.LibraryID, AnyLevel: true, Levels: mediaLevels, Policy: q.Policy, ViewerID: q.ViewerID}
	branchWhere, branchArgs, _, empty, err := s.buildBrowsePredicates(ctx, branch, "", "", "idx", "int", false, false, q.Limit, browseTallyInfo{})
	if err != nil || empty {
		return BrowsePage{TotalExact: empty}, err
	}
	var containerArgs []any
	isContainer := "0=1"
	if len(containers) > 0 {
		isContainer = "i.playable=0 AND i.level IN (" + store.Placeholders(len(containers)) + ")"
		for _, level := range containers {
			containerArgs = append(containerArgs, level)
		}
	}
	isPG := store.DialectOf(s.db) == store.Postgres
	sep, idx, collation := "char(1)", "printf('%020lld', i.idx+2147483648)", " COLLATE BINARY"
	if isPG {
		sep, idx, collation = "chr(1)", "lpad(CAST(i.idx+2147483648 AS TEXT),20,'0')", ` COLLATE "C"`
	}
	if tracks {
		idx = "i.track_order"
	}
	prefix := func(order bool) string {
		columns, root, child := "item_ref,depth,is_container", "", ""
		if order {
			key := idx + " || " + sep + " || i.item_ref || " + sep
			columns += ",path"
			root, child = ","+key, ",w.path || "+key
		}
		return "WITH RECURSIVE walk(" + columns + ") AS (" +
			"SELECT i.item_ref,1,(" + isContainer + ")" + root + " FROM plugin_items i WHERE i.parent_ref=? AND (" + branchWhere + ")" +
			" UNION ALL SELECT i.item_ref,w.depth+1,(" + isContainer + ")" + child +
			" FROM walk w JOIN plugin_items i ON i.parent_ref=w.item_ref WHERE w.is_container AND w.depth<? AND (" + branchWhere + ")) "
	}
	bind := append(append([]any(nil), containerArgs...), q.ParentRef)
	bind = append(bind, branchArgs...)
	bind = append(bind, containerArgs...)
	bind = append(bind, maxDepth)
	bind = append(bind, branchArgs...)
	q.ParentRef, q.AnyLevel = "", true
	where, args, _, empty, err := s.buildBrowsePredicates(ctx, q, "", "", "idx", "int", false, false, q.Limit, browseTallyInfo{})
	if err != nil || empty {
		return BrowsePage{TotalExact: empty}, err
	}
	if len(q.Levels) == 0 {
		where += " AND NOT w.is_container"
	}
	scope := " FROM walk w JOIN plugin_items i ON i.item_ref=w.item_ref WHERE " + where
	bind = append(bind, args...)
	page := BrowsePage{TotalExact: true}
	if err := s.catalogueReader(ctx).QueryRowContext(ctx, prefix(false)+"SELECT COUNT(*)"+scope, bind...).Scan(&page.Total); err != nil {
		return BrowsePage{}, err
	}
	if q.Offset >= page.Total {
		return page, nil
	}
	query := prefix(true) + "SELECT " + prefixedItemCols("i.") + scope + " ORDER BY w.path" + collation + " LIMIT ? OFFSET ?"
	page.Items, err = s.queryItems(ctx, query, append(bind, min(q.Limit, MaxBrowseLimit), max(q.Offset, 0)), true)
	return page, err
}
