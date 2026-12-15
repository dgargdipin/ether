package localmedia

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// PersonalSecondarySort maps the comparator used by the mixed and filtered
// personal views. Unrated and undated personal entries tie by rating key.
func PersonalSecondarySort(sort core.SortOrder, desc bool) int {
	switch sort {
	case core.SortReleased, core.SortYear, core.SortRating, core.SortPopularity, core.SortAdded:
		return personalOrderKey
	case core.SortTitle:
		if desc {
			return personalOrderNameDesc
		}
		return personalOrderName
	case core.SortDuration:
		if desc {
			return personalOrderRuntimeDesc
		}
		return personalOrderRuntime
	case core.SortIndex:
		if desc {
			return personalOrderIndexDesc
		}
		return personalOrderIndex
	default:
		return 0
	}
}

type secondaryGroup struct {
	scope personalWatchScope
	kind  int
}

type secondaryNode struct {
	prefix string
	groups []personalWatchBucket
}

func (n secondaryNode) total() (total int) {
	for _, g := range n.groups {
		total += g.size
	}
	return
}

func (n secondaryNode) branch() bool {
	for _, g := range n.groups {
		if g.split {
			return true
		}
	}
	return false
}

type secondaryRow struct {
	key   string
	id    int64
	group int
}

func compareSecondaryRows(a, b secondaryRow) int { return strings.Compare(a.key, b.key) }

func secondaryGroupRows(ctx context.Context, g secondaryGroup, idx int, prefix string) ([]secondaryRow, error) {
	pick, args := g.scope.pick(prefix, 0, personalRankSpan)
	rows, err := g.scope.tx.QueryContext(ctx, pick, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var result []secondaryRow
	for rows.Next() {
		r := secondaryRow{group: idx}
		if err := rows.Scan(&r.id, &r.key); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

func secondaryChildren(ctx context.Context, groups []secondaryGroup, n secondaryNode) ([]secondaryNode, error) {
	children := map[string][]personalWatchBucket{}
	for i, g := range groups {
		parent := n.groups[i]
		if parent.size == 0 {
			continue
		}
		var buckets []personalWatchBucket
		if parent.split {
			var err error
			buckets, err = g.scope.buckets(ctx, n.prefix)
			if err != nil {
				return nil, err
			}
		} else {
			// This kind stopped splitting earlier than the other. It
			// contributes at most one leaf of keys to this level.
			items, err := secondaryGroupRows(ctx, g, i, n.prefix)
			if err != nil {
				return nil, err
			}
			for _, r := range items {
				key := r.key[:min(len(r.key), len(n.prefix)+1)]
				if len(buckets) > 0 && buckets[len(buckets)-1].prefix == key {
					buckets[len(buckets)-1].size++
				} else {
					buckets = append(buckets, personalWatchBucket{prefix: key, size: 1})
				}
			}
		}
		for _, b := range buckets {
			parts := children[b.prefix]
			if parts == nil {
				parts = make([]personalWatchBucket, len(groups))
			}
			parts[i] = b
			children[b.prefix] = parts
		}
	}
	keys := make([]string, 0, len(children))
	for key := range children {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	out := make([]secondaryNode, 0, len(keys))
	for _, key := range keys {
		out = append(out, secondaryNode{prefix: key, groups: children[key]})
	}
	return out, nil
}

func secondaryLeaf(ctx context.Context, groups []secondaryGroup, n secondaryNode) ([]secondaryRow, error) {
	var out []secondaryRow
	for i, g := range groups {
		if n.groups[i].size == 0 {
			continue
		}
		rows, err := secondaryGroupRows(ctx, g, i, n.prefix)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	slices.SortFunc(out, compareSecondaryRows)
	return out, nil
}

func seekSecondary(ctx context.Context, groups []secondaryGroup, n secondaryNode, offset int) (secondaryNode, int, error) {
	for n.branch() {
		children, err := secondaryChildren(ctx, groups, n)
		if err != nil {
			return n, 0, err
		}
		found := false
		for _, child := range children {
			total := child.total()
			if offset < total {
				n, found = child, true
				break
			}
			offset -= total
		}
		if !found {
			return n, 0, sql.ErrNoRows
		}
	}
	return n, offset, nil
}

func secondaryAnchor(ctx context.Context, groups []secondaryGroup, n secondaryNode, key core.RatingKey) (int, bool, error) {
	var sortKey string
	for _, g := range groups {
		id, ok := key.LocalFileID()
		if g.kind == 0 {
			id, ok = key.LocalFolderID()
		} else if g.kind == mixedMovie || g.kind == mixedShow {
			id = int64(key)
			ok = (g.kind == mixedMovie && key.Kind() == core.KindMovie) || (g.kind == mixedShow && key.Kind() == core.KindShow)
		}
		if !ok {
			continue
		}
		err := g.scope.tx.QueryRowContext(ctx, "SELECT sort_key FROM local_personal_rank_rows WHERE "+personalRankWhere+
			" AND entry_id=?", append(g.scope.group, id)...).Scan(&sortKey)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, ErrNotFound
		}
		if err != nil {
			return 0, false, err
		}
		break
	}
	if sortKey == "" {
		return 0, false, ErrNotFound
	}
	var rank int
	for n.branch() {
		children, err := secondaryChildren(ctx, groups, n)
		if err != nil {
			return 0, false, err
		}
		found := false
		for _, child := range children {
			if strings.HasPrefix(sortKey, child.prefix) {
				n, found = child, true
				break
			}
			if child.prefix > sortKey {
				return rank, false, nil
			}
			rank += child.total()
		}
		if !found {
			return rank, false, nil
		}
	}
	rows, err := secondaryLeaf(ctx, groups, n)
	if err != nil {
		return 0, false, err
	}
	for _, r := range rows {
		if r.key >= sortKey {
			return rank, r.key == sortKey, nil
		}
		rank++
	}
	return rank, false, nil
}

func (s *Service) browseSecondary(ctx context.Context, library core.LibraryID, q PersonalBrowse, limit, offset int) (PersonalDirectoryPage, error) {
	var page PersonalDirectoryPage
	tx, err := s.personalReadSnapshot(ctx)
	if err != nil {
		return page, err
	}
	defer func() { _ = tx.Rollback() }()
	var groups []secondaryGroup
	var root secondaryNode
	for kind, include := range []bool{q.Folders, q.Videos} {
		if !include {
			continue
		}
		scope, err := newPersonalWatchScope(ctx, tx, library, q, kind)
		if err != nil {
			return page, err
		}
		nodes, err := scope.buckets(ctx, "~")
		if err != nil {
			return page, err
		}
		if len(nodes) > 0 && nodes[0].size > 0 {
			groups = append(groups, secondaryGroup{scope: scope, kind: kind})
			root.groups = append(root.groups, nodes[0])
		}
	}
	chosen, total, err := secondaryWindow(ctx, groups, root, q, limit, offset)
	if err != nil {
		return page, err
	}
	page.Total = total
	keys := make([][]any, len(groups))
	for _, r := range chosen {
		keys[r.group] = append(keys[r.group], r.key)
		page.Order = append(page.Order, ratingFromSecondary(groups[r.group].kind, r.id))
	}
	for i, group := range groups {
		if len(keys[i]) == 0 {
			continue
		}
		pick := "SELECT entry_id,sort_key AS sort_value FROM local_personal_rank_rows WHERE " + personalRankWhere +
			" AND sort_key IN (" + personalPlaceholders(len(keys[i])) + ")"
		if _, err := appendPersonalRows(ctx, tx, library, &page, group.kind, pick, " ASC", append(group.scope.group, keys[i]...)); err != nil {
			return page, err
		}
	}
	return page, nil
}

func secondaryWindow(ctx context.Context, groups []secondaryGroup, root secondaryNode, q PersonalBrowse, limit, offset int) ([]secondaryRow, int, error) {
	total := root.total()
	pageTotal := total
	anchor := q.After
	if q.StartAt != 0 {
		anchor = q.StartAt
	}
	if q.AdjacentTo != 0 {
		anchor = q.AdjacentTo
	}
	if anchor != 0 {
		at, present, err := secondaryAnchor(ctx, groups, root, anchor)
		if err != nil {
			return nil, 0, err
		}
		switch {
		case q.AdjacentTo != 0:
			if !present {
				return nil, 0, ErrNotFound
			}
			start := max(0, at-1)
			pageTotal = min(at+2, total) - start
			limit = min(limit, max(0, pageTotal-offset))
			offset += start
		case q.StartAt != 0:
			if !present {
				return nil, 0, ErrNotFound
			}
			pageTotal = total - at
			offset += at
		default:
			offset += at
			if present {
				offset++
			}
		}
	}
	var chosen []secondaryRow
	for limit > 0 && offset < total {
		node, within, err := seekSecondary(ctx, groups, root, offset)
		if err != nil {
			return nil, 0, err
		}
		rows, err := secondaryLeaf(ctx, groups, node)
		if err != nil {
			return nil, 0, err
		}
		if within >= len(rows) {
			return nil, 0, errors.New("secondary personal ranks disagree with stored membership")
		}
		batch := rows[within:min(len(rows), within+limit)]
		chosen = append(chosen, batch...)
		limit, offset = limit-len(batch), offset+len(batch)
	}
	return chosen, pageTotal, nil
}

func ratingFromSecondary(kind int, id int64) core.RatingKey {
	switch kind {
	case 0:
		return core.LocalFolderKey(id)
	case 1:
		return core.LocalKey(id)
	default:
		return core.RatingKey(id)
	}
}

// BrowseMixedTitleKeys seeks the common title ordering across the admitted
// personal and catalogue kinds. The caller applies the library's policy.
func (s *Service) BrowseMixedTitleKeys(ctx context.Context, library core.LibraryID, q PersonalBrowse, movies, shows bool) ([]core.RatingKey, int, error) {
	if s == nil || !libraryAllowed(ctx, library) {
		return nil, 0, nil
	}
	limit, offset := normalizePersonalPageBounds(q.Limit, q.Offset)
	tx, err := s.personalReadSnapshot(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	q.Secondary = PersonalSecondarySort(core.SortTitle, q.Desc)
	var groups []secondaryGroup
	for kind, include := range []bool{q.Folders, q.Videos, false, movies, shows} {
		if !include {
			continue
		}
		scope, err := newPersonalWatchScope(ctx, tx, library, q, kind)
		if err != nil {
			return nil, 0, err
		}
		if kind >= mixedMovie {
			name := mixedNameScope
			if q.Desc {
				name = mixedNameDescScope
			}
			scope.group = []any{int64(library), name, kind, 1, 2}
		}
		groups = append(groups, secondaryGroup{scope: scope, kind: kind})
	}
	var rows []secondaryRow
	var total int
	if q.Watched == nil && q.Favorite == nil && q.After == 0 && q.StartAt == 0 && q.AdjacentTo == 0 && offset <= personalRankSpan-limit {
		rows, total, err = secondaryHead(ctx, groups, offset, limit)
	} else {
		var root secondaryNode
		nonempty := groups[:0]
		for _, g := range groups {
			nodes, err := g.scope.buckets(ctx, "~")
			if err != nil {
				return nil, 0, err
			}
			if len(nodes) > 0 && nodes[0].size > 0 {
				nonempty = append(nonempty, g)
				root.groups = append(root.groups, nodes[0])
			}
		}
		groups = nonempty
		rows, total, err = secondaryWindow(ctx, groups, root, q, limit, offset)
	}
	if err != nil {
		return nil, 0, err
	}
	keys := make([]core.RatingKey, 0, len(rows))
	for _, r := range rows {
		keys = append(keys, ratingFromSecondary(groups[r.group].kind, r.id))
	}
	return keys, total, nil
}

// An entry beyond offset+limit in its own kind cannot be in the merged
// window. Read just these index heads and the exact root counts in the same
// transaction, without walking bucket levels or fetching whole leaves.
func secondaryHead(ctx context.Context, groups []secondaryGroup, offset, limit int) ([]secondaryRow, int, error) {
	var head []secondaryRow
	var total int
	for i, g := range groups {
		args := append(slices.Clone(g.scope.group), g.scope.group...)
		rows, err := g.scope.tx.QueryContext(ctx, `SELECT entry_id,sort_key,
			(SELECT total FROM local_personal_rank_counts WHERE `+personalRankWhere+` AND prefix='')
			FROM local_personal_rank_rows WHERE `+personalRankWhere+` ORDER BY sort_key LIMIT ?`, append(args, offset+limit)...)
		if err != nil {
			return nil, 0, err
		}
		var count int
		for rows.Next() {
			r := secondaryRow{group: i}
			if err := rows.Scan(&r.id, &r.key, &count); err != nil {
				_ = rows.Close()
				return nil, 0, err
			}
			head = append(head, r)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, 0, err
		}
		total += count
	}
	slices.SortFunc(head, compareSecondaryRows)
	return head[min(offset, len(head)):min(offset+limit, len(head))], total, nil
}
