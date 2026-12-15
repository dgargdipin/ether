package store

import (
	"context"
	"database/sql"
)

// LockViewerMembership serializes changes to viewer access and sign-in
// lineage. Take it before updating individual viewers or their grants.
func LockViewerMembership(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE auth_membership_epoch SET epoch=epoch WHERE id=1`)
	return err
}
