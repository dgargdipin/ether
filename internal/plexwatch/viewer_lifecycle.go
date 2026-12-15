package plexwatch

import (
	"context"
	"database/sql"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// Per-viewer lifecycle for this component's tables: how a viewer's rows
// are purged on removal and moved on merge. See store.RegisterViewerTable.
func init() {
	store.RegisterViewerSealedTable("plexwatch", "plexwatch_account", "", func(id int64, _, _ string) []string { return plexWatchTokenContext(id) }, moveAccountFence, "token")
	store.RegisterViewerTable("plexwatch", "plexwatch_fence", "user_id", store.ViewerMergeMove)
	store.RegisterViewerSealedTable("plexwatch", "plexwatch_pin", "", func(id int64, _, _ string) []string { return plexWatchPINContext(id) }, nil, "code")
	// Last-read Plex state is per account; a merged viewer reads it again.
	store.RegisterViewerTable("plexwatch", "plexwatch_remote", "user_id", store.ViewerMergeDrop)
	store.RegisterViewerTable("plexwatch", "plexwatch_expand", "user_id", store.ViewerMergeDrop)
}

// Server-to-server sync. A merged viewer keeps a mapping only where the
// target had none on that server; echo and unmatched rows are rebuilt by
// the next pass (read-before-write keeps that from double-sending).
func init() {
	store.RegisterViewerTable("plexwatch_pms", "plexwatch_pms_viewer", "user_id", store.ViewerMergeMove, "server_id")
	store.RegisterViewerTable("plexwatch_pms", "plexwatch_pms_sent", "user_id", store.ViewerMergeDrop)
	store.RegisterViewerTable("plexwatch_pms", "plexwatch_pms_unmatched", "user_id", store.ViewerMergeDrop)
}

func plexWatchTokenContext(id int64) []string {
	return []string{"plexwatch", "token", config.FieldContext(id), tokenSealLabel}
}

func plexWatchPINContext(id int64) []string {
	return []string{"plexwatch", "pin", config.FieldContext(id)}
}

// A disconnected destination can already have a newer fence. Give an incoming
// account a fresh generation so it can send immediately without inheriting
// pending sync work for either viewer's previous account.
func moveAccountFence(ctx context.Context, tx *sql.Tx, fromID, intoID int64) error {
	var generation int64
	err := tx.QueryRowContext(ctx, `INSERT INTO plexwatch_fence(user_id,generation)
  SELECT ?, token_generation+1 FROM plexwatch_account WHERE user_id=?
  ON CONFLICT(user_id) DO UPDATE SET generation=CASE
   WHEN plexwatch_fence.generation>=excluded.generation THEN plexwatch_fence.generation+1
   ELSE excluded.generation END
  RETURNING generation`, intoID, fromID).Scan(&generation)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE plexwatch_account SET token_generation=? WHERE user_id=?`, generation, fromID)
	return err
}
