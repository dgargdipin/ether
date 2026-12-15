package identity

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

// Per-viewer lifecycle for this component's tables: how a viewer's rows
// are purged on removal and moved on merge. See store.RegisterViewerTable.
// Owner API grants never move to another viewer: the merge leaves them on
// the source, whose purge then deletes them.
func init() {
	store.RegisterViewerTable("identity", "identity_web_codes", "viewer_id", store.ViewerMergeDrop)
	store.RegisterViewerPurge("identity", []string{"identity_grants"}, func(ctx context.Context, tx *sql.Tx, viewerID int64) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM identity_grants WHERE viewer_id=?`, viewerID)
		return err
	})
	store.RegisterViewerMerge("identity", []string{"identity_grants"}, func(ctx context.Context, tx *sql.Tx, fromID, intoID int64) error {
		if err := store.MoveViewerSealedRows(ctx, tx,
			`SELECT xtream_username,xtream_password FROM identity_grants WHERE viewer_id=? AND xtream_password<>'' AND surface<>'owner-api'`,
			`UPDATE identity_grants SET viewer_id=?,xtream_password=? WHERE viewer_id=? AND xtream_username=? AND xtream_password=? AND surface<>'owner-api'`,
			fromID, intoID, xtreamPasswordContext); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE identity_grants SET viewer_id=? WHERE viewer_id=? AND surface<>'owner-api' AND xtream_password=''`, intoID, fromID)
		return err
	})
	store.RegisterViewerTable("identity", "identity_refresh_families", "viewer_id", store.ViewerMergeUnion)
	store.RegisterViewerTable("identity", "identity_invites", "viewer_id", store.ViewerMergeUnion)
	// Keep the request hash reserved after removal or merge so a retry
	// cannot recreate the viewer.
	store.RegisterViewerPurge("identity", []string{"identity_invite_requests"}, func(ctx context.Context, tx *sql.Tx, viewerID int64) error {
		_, err := tx.ExecContext(ctx, `UPDATE identity_invite_requests SET viewer_id=NULL WHERE viewer_id=?`, viewerID)
		return err
	})
	store.RegisterViewerTable("identity", "identity_quickconnect", "viewer_id", store.ViewerMergeDrop)
	store.RegisterViewerTable("identity", "identity_grant_revocations", "viewer_id", store.ViewerMergeDrop)
	store.RegisterViewerTable("identity", "identity_viewer_times", "viewer_id", store.ViewerMergeMove)
	store.RegisterViewerTable("identity", "frontend_preferences", "viewer_id", store.ViewerMergeMove, "surface", "client", "pref_key")
}
