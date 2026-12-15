package notify

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

// Per-viewer lifecycle for this component's tables: how a viewer's rows
// are purged on removal and moved on merge. See store.RegisterViewerTable.
func init() {
	store.RegisterViewerTable("viewer_alerts", "viewer_alert_preferences", "viewer_id", store.ViewerMergeMove)
	store.RegisterViewerTable("viewer_alerts", "viewer_episode_alerts", "viewer_id", store.ViewerMergeMove, "episode_key")
	store.RegisterViewerTable("viewer_alerts", "viewer_episode_scan", "viewer_id", store.ViewerMergeMove)
	store.RegisterViewerTable("viewer_alerts", "viewer_episode_seen", "viewer_id", store.ViewerMergeMove, "episode_key")
	tables := []string{"viewer_push_subscriptions"}
	store.RegisterViewerPurge("viewer_alerts", tables, func(ctx context.Context, tx *sql.Tx, viewerID int64) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM viewer_push_subscriptions WHERE viewer_id=?`, viewerID)
		return err
	})
	store.RegisterViewerMerge("viewer_alerts", tables, func(ctx context.Context, tx *sql.Tx, fromID, intoID int64) error {
		return store.MoveViewerSealedRows(ctx, tx,
			`SELECT endpoint_hash,subscription FROM viewer_push_subscriptions WHERE viewer_id=?`,
			`UPDATE viewer_push_subscriptions SET viewer_id=?,subscription=? WHERE viewer_id=? AND endpoint_hash=? AND subscription=?`,
			fromID, intoID, viewerPushContext)
	})
	store.RegisterViewerTable("viewer_alerts", "viewer_push_claims", "viewer_id", store.ViewerMergeMove, "episode_key", "endpoint_hash")
}
