package pluginitems

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// WatchActivity reads dated watch positions for a viewer's plugin items.
// A non-empty plugin ID scopes the indexed join to that plugin.
func (s *Service) WatchActivity(ctx context.Context, viewer int64, pluginID string) (map[core.ItemRef]time.Time, error) {
	q := `SELECT i.item_ref, w.last_viewed_at
		FROM state_watch w JOIN plugin_items i ON i.seq = w.rating_key - ?
		WHERE w.user_id = ? AND w.rating_key > ? AND w.rating_key < ? AND w.last_viewed_at > 0`
	args := []any{core.PluginKeyOffset, viewer, core.PluginKeyOffset, core.PluginKeyOffset + core.PluginKeyMaxSeq}
	if pluginID != "" {
		q += " AND i.plugin_id = ?"
		args = append(args, pluginID)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[core.ItemRef]time.Time)
	for rows.Next() {
		var ref core.ItemRef
		var at int64
		if err := rows.Scan(&ref, &at); err != nil {
			return nil, err
		}
		out[ref] = time.Unix(0, at)
	}
	return out, rows.Err()
}
