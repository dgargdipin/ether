package collections

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Collections are shared server content, not personal data: removing a
// viewer keeps the collections they made and only drops their name from
// them (owner_user_id 0 is a server-owned collection). A merge hands
// their collections to the surviving viewer.
func init() {
	// Updating a spec's owner moves its release and scope projections and
	// applies the corresponding decrement and increment to the owners' counts.
	tables := []string{"collections_specs", "collections_console_favorites", "collections_release_projection", "collections_release_totals",
		"collections_scope_projection", "collections_scope_totals"}
	store.RegisterViewerPurge("collections", tables, func(ctx context.Context, tx *sql.Tx, viewerID int64) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM collections_console_favorites WHERE user_id=?`, viewerID); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT m.key FROM collections_specs s
			CROSS JOIN collections_members m WHERE s.owner_user_id=? AND s.builtin=0
			AND m.spec_id=s.id AND m.shared=1 AND m.key>? AND m.key<?`, viewerID, core.LocalKey(0), core.AllocatedEpisodeBase)
		if err != nil {
			return err
		}
		var keys []core.RatingKey
		for rows.Next() {
			var key core.RatingKey
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return err
			}
			if key.IsPluginKey() {
				keys = append(keys, key)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE collections_specs SET owner_user_id=0 WHERE owner_user_id=?`, viewerID); err != nil {
			return err
		}
		if len(keys) == 0 {
			return nil
		}
		d, err := store.ViewerTransactionDialect(ctx, tx)
		if err != nil {
			return err
		}
		return store.StagePluginShelfChanges(ctx, tx, d, keys)
	})
	store.RegisterViewerMerge("collections", tables, func(ctx context.Context, tx *sql.Tx, fromID, intoID int64) error {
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
