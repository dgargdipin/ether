package pluginitems

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("pluginitems", 53, `
CREATE INDEX IF NOT EXISTS plugin_items_updated_asc ON plugin_items(library_id, updated_at, item_ref);
CREATE INDEX IF NOT EXISTS plugin_items_updated_desc ON plugin_items(library_id, updated_at DESC, item_ref);
CREATE INDEX IF NOT EXISTS plugin_items_level_updated_asc ON plugin_items(library_id, level, updated_at, item_ref);
CREATE INDEX IF NOT EXISTS plugin_items_level_updated_desc ON plugin_items(library_id, level, updated_at DESC, item_ref);
CREATE INDEX IF NOT EXISTS plugin_items_parent_updated_asc ON plugin_items(library_id, parent_ref, updated_at, item_ref);
CREATE INDEX IF NOT EXISTS plugin_items_parent_updated_desc ON plugin_items(library_id, parent_ref, updated_at DESC, item_ref);
`)
}

const collectionUpdateTimeDDL = `
UPDATE plugin_collection_items AS r SET updated_at=COALESCE(
    (SELECT i.updated_at FROM plugin_items i WHERE i.item_ref=r.source_ref), 0);
CREATE INDEX IF NOT EXISTS plugin_collection_updated_at_asc ON plugin_collection_items(collection_id, library_id, updated_at, item_ref) WHERE live=1;
CREATE INDEX IF NOT EXISTS plugin_collection_updated_at_desc ON plugin_collection_items(collection_id, library_id, updated_at DESC, item_ref) WHERE live=1;
`

const refreshCollectionUpdateTime = `UPDATE plugin_collection_items SET updated_at=NEW.updated_at WHERE source_ref=NEW.item_ref;`

func applyCollectionUpdateTime(dialect store.Dialect, triggers string) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		if !hasColumnTx(ctx, tx, dialect, "plugin_collection_items", "updated_at") {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE plugin_collection_items ADD COLUMN updated_at BIGINT NOT NULL DEFAULT 0"); err != nil {
				return err
			}
		}
		if dialect == store.Postgres {
			if err := analyzePostgresBackfill(ctx, tx, "plugin_items", "plugin_collection_items"); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, collectionUpdateTimeDDL+triggers)
		return err
	}
}

func init() {
	store.Register("pluginitems", 55, "SELECT 1;")
	store.RegisterSQLiteApply("pluginitems", 55, applyCollectionUpdateTime(store.SQLite, `
CREATE TRIGGER IF NOT EXISTS plugin_collection_updated_at_insert AFTER INSERT ON plugin_items
WHEN EXISTS (SELECT 1 FROM plugin_collection_items WHERE source_ref=NEW.item_ref)
BEGIN `+refreshCollectionUpdateTime+` END;
CREATE TRIGGER IF NOT EXISTS plugin_collection_updated_at_change AFTER UPDATE OF updated_at ON plugin_items
WHEN OLD.updated_at<>NEW.updated_at
BEGIN `+refreshCollectionUpdateTime+` END;
`))
	store.RegisterPostgresApply("pluginitems", 55, applyCollectionUpdateTime(store.Postgres, `
CREATE OR REPLACE FUNCTION plugin_sync_collection_updated_at() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='INSERT' OR OLD.updated_at<>NEW.updated_at THEN
        `+refreshCollectionUpdateTime+`
    END IF;
    RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS plugin_collection_updated_at_sync ON plugin_items;
CREATE TRIGGER plugin_collection_updated_at_sync AFTER INSERT OR UPDATE OF updated_at ON plugin_items
    FOR EACH ROW EXECUTE FUNCTION plugin_sync_collection_updated_at();
`))
}
