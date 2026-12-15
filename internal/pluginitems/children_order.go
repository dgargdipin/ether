package pluginitems

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("pluginitems", 30, `
CREATE INDEX IF NOT EXISTS plugin_items_parent_order ON plugin_items(library_id, parent_ref, idx, item_ref)
	WHERE parent_ref <> '';`)
}

// StoredChildrenAfter pages one parent's raw children in index order without a
// total, art hydration, or visibility predicates that could scan past the page.
func (s *Service) StoredChildrenAfter(ctx context.Context, lib core.LibraryID, parent core.ItemRef, after core.KindItem, limit int, music bool) ([]core.KindItem, bool, error) {
	from, col, index := "plugin_items", "idx", "plugin_items_parent_order"
	var boundary any = after.Index
	if music {
		col, index, boundary = "track_order", "plugin_items_children_track_order_asc", after.TrackOrder
	}
	if store.DialectOf(s.db) == store.SQLite {
		from += " INDEXED BY " + index
	}
	query := `SELECT ` + itemCols + ` FROM ` + from + ` WHERE library_id = ? AND parent_ref = ? AND parent_ref <> ''`
	args := []any{int64(lib), string(parent)}
	if after.Ref != "" {
		query += " AND (" + col + ", item_ref) > (?, ?)"
		args = append(args, boundary, string(after.Ref))
	}
	query += " ORDER BY " + col + ", item_ref LIMIT ?"
	items, err := s.queryItems(ctx, query, append(args, limit+1), false)
	if len(items) > limit {
		return items[:limit], true, err
	}
	return items, false, err
}
