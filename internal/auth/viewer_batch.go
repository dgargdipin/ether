package auth

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

// QueryViewerBatch runs a read that joins other components' data to the
// requested viewers in a single snapshot. The query may use the
// requested_viewers CTE, which exposes id, active and origin. Pass a
// leading comma when adding another CTE before the SELECT.
func (s *Service) QueryViewerBatch(ctx context.Context, ids []int64, query string) (*sql.Rows, error) {
	keys, arg := store.IntegerKeyRows(store.DialectOf(s.db), ids)
	return s.db.QueryContext(ctx, `WITH wanted_viewer_ids(id) AS (`+keys+`),
requested_viewers AS (
 SELECT u.id,u.active,u.origin FROM wanted_viewer_ids w JOIN auth_users u ON u.id=w.id
) `+query, arg)
}
