package collections

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("collections", 21, "SELECT 1;")
	store.RegisterSQLiteApply("collections", 21, func(ctx context.Context, tx *sql.Tx) error {
		return migrateOrphanCollectionRows(ctx, tx, store.SQLite)
	})
	store.RegisterPostgresApply("collections", 21, func(ctx context.Context, tx *sql.Tx) error {
		return migrateOrphanCollectionRows(ctx, tx, store.Postgres)
	})
}

func migrateOrphanCollectionRows(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	if exists, err := migrationTableExists(ctx, tx, dialect, "personalize_pages"); err != nil || !exists {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, slug, builtin FROM collections_specs`)
	if err != nil {
		return err
	}
	defer rows.Close()
	ids := map[int64]bool{}
	slugs := map[string]bool{}
	for rows.Next() {
		var id int64
		var slug string
		var builtin int
		if err := rows.Scan(&id, &slug, &builtin); err != nil {
			return err
		}
		ids[id] = true
		if builtin != 0 && slug != "" {
			slugs[slug] = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	return pruneCollectionPageRows(ctx, tx, func(src core.RowSource) bool {
		if strings.HasPrefix(src.Kind, "plugin:") {
			return false
		}
		return src.ReferencesCollection(func(ref string) bool {
			ref = strings.TrimSpace(ref)
			if strings.HasPrefix(ref, "ether-row-") {
				return false
			}
			if id, err := strconv.ParseInt(ref, 10, 64); err == nil {
				return !ids[id]
			}
			return !slugs[ref]
		})
	})
}
