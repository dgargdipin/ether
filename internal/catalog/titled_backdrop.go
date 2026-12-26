package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "catalog_titled_backdrop"
	store.RegisterAfter(component, "catalog")
	store.Register(component, 1, `CREATE TABLE IF NOT EXISTS catalog_titled_backdrops (
	key BIGINT PRIMARY KEY,
	path TEXT NOT NULL DEFAULT '',
	language TEXT NOT NULL DEFAULT ''
);`)
}

func saveTitledBackdrop(ctx context.Context, tx *sql.Tx, t core.Title, o upsertOpts) error {
	if t.TitledBackdropPath != "" {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO catalog_titled_backdrops(key, path, language) VALUES(?,?,?)
			 ON CONFLICT(key) DO UPDATE SET path=excluded.path, language=excluded.language
			 WHERE catalog_titled_backdrops.path<>excluded.path OR catalog_titled_backdrops.language<>excluded.language`,
			int64(t.Key), t.TitledBackdropPath, t.TitledBackdropLanguage)
		return err
	}
	if o.replaceMetadata && o.detail {
		_, err := tx.ExecContext(ctx, `DELETE FROM catalog_titled_backdrops WHERE key=?`, int64(t.Key))
		return err
	}
	return nil
}

// TitledBackdrop returns the persisted language-tagged landscape backdrop path
// and ISO 639-1 language tag captured during the title's detail fetch, if any.
func (c *Catalog) TitledBackdrop(ctx context.Context, key core.RatingKey) (path, lang string) {
	if c == nil || c.db == nil || key == 0 {
		return "", ""
	}
	if err := c.db.QueryRowContext(ctx, `SELECT path, language FROM catalog_titled_backdrops WHERE key=?`, int64(key)).Scan(&path, &lang); err != nil {
		return "", ""
	}
	return path, lang
}
