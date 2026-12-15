package collections

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

// Collections are shared server content, not personal data: removing a
// viewer keeps the collections they made and only drops their name from
// them (owner_user_id 0 is a server-owned collection). A merge hands
// their collections to the surviving viewer.
func init() {
	store.RegisterViewerPurge("collections", []string{"collections_specs", "collections_console_favorites"}, func(ctx context.Context, tx *sql.Tx, viewerID int64) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM collections_console_favorites WHERE user_id=?`, viewerID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE collections_specs SET owner_user_id=0 WHERE owner_user_id=?`, viewerID)
		return err
	})
	store.RegisterViewerMerge("collections", []string{"collections_specs", "collections_console_favorites"}, func(ctx context.Context, tx *sql.Tx, fromID, intoID int64) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO collections_console_favorites (user_id,spec_id)
SELECT ?,spec_id FROM collections_console_favorites WHERE user_id=? ON CONFLICT (user_id,spec_id) DO NOTHING`, intoID, fromID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM collections_console_favorites WHERE user_id=?`, fromID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE collections_specs SET owner_user_id=? WHERE owner_user_id=?`, intoID, fromID)
		return err
	})
}
