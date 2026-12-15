package viewerpolicy

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("viewer_policy", 11, "SELECT 1;")
	store.RegisterSQLiteApply("viewer_policy", 11, func(ctx context.Context, tx *sql.Tx) error {
		var present int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='catalog_owner_tags'`).Scan(&present); err != nil || present == 0 {
			return err
		}
		for _, event := range []string{"insert", "update", "delete"} {
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS viewer_policy_catalog_owner_tags_%s AFTER %s ON catalog_owner_tags BEGIN UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1; END;`, event, event)); err != nil {
				return err
			}
		}
		return nil
	})
	store.RegisterDialect("viewer_policy", 11, store.Postgres, pgGuard("catalog_owner_tags", pgRowsChangedTriggers("catalog_owner_tags")))
}
