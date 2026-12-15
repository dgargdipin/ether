package pluginitems

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const collectionFieldDDL = `
CREATE TABLE IF NOT EXISTS plugin_collection_fields (
    collection_id BIGINT NOT NULL,
    library_id BIGINT NOT NULL,
    item_ref TEXT NOT NULL,
    field TEXT NOT NULL,
    v_int BIGINT NOT NULL,
    v_real DOUBLE PRECISION NOT NULL,
    PRIMARY KEY(collection_id,item_ref,field,v_int)
);
CREATE INDEX IF NOT EXISTS plugin_collection_field_int ON plugin_collection_fields(collection_id,library_id,field,v_int,item_ref);
CREATE INDEX IF NOT EXISTS plugin_collection_field_real ON plugin_collection_fields(collection_id,library_id,field,v_real,item_ref);
`

const collectionFieldInsert = `INSERT INTO plugin_collection_fields (collection_id,library_id,item_ref,field,v_int,v_real)
    SELECT r.collection_id,r.library_id,r.item_ref,NEW.field,NEW.v_int,NEW.v_real
    FROM plugin_collection_items r WHERE r.item_ref=NEW.item_ref AND NEW.v_text=''
    ON CONFLICT(collection_id,item_ref,field,v_int) DO UPDATE SET v_real=excluded.v_real,library_id=excluded.library_id;`

const collectionFieldDelete = `DELETE FROM plugin_collection_fields
    WHERE collection_id IN (SELECT collection_id FROM plugin_collection_items WHERE item_ref=OLD.item_ref)
    AND item_ref=OLD.item_ref AND field=OLD.field AND v_int=OLD.v_int AND OLD.v_text='';`

const collectionFieldRebuildInsert = `INSERT INTO plugin_collection_fields (collection_id,library_id,item_ref,field,v_int,v_real)
    SELECT r.collection_id,r.library_id,f.item_ref,f.field,f.v_int,f.v_real`

const collectionFieldRebuild = collectionFieldRebuildInsert + `
 FROM plugin_collection_items r JOIN plugin_item_fields f ON f.item_ref=r.item_ref
 WHERE r.live=1 AND f.v_text=''`

const pgCollectionFieldRestore = `
 INSERT INTO plugin_collection_fields(collection_id,library_id,item_ref,field,v_int,v_real,rating_level)
 SELECT r.collection_id,r.library_id,f.item_ref,f.field,f.v_int,f.v_real,r.rating_level
 FROM plugin_collection_items r JOIN plugin_item_fields f ON f.item_ref=r.item_ref
 WHERE r.live=1 AND f.v_text=''`

func init() {
	const sqliteDDL = collectionFieldDDL + `
CREATE TRIGGER IF NOT EXISTS plugin_collection_field_insert AFTER INSERT ON plugin_item_fields
    WHEN NEW.v_text='' BEGIN ` + collectionFieldInsert + ` END;
CREATE TRIGGER IF NOT EXISTS plugin_collection_field_update AFTER UPDATE ON plugin_item_fields
    WHEN OLD.v_text='' OR NEW.v_text='' BEGIN ` + collectionFieldDelete + collectionFieldInsert + ` END;
CREATE TRIGGER IF NOT EXISTS plugin_collection_field_delete AFTER DELETE ON plugin_item_fields
    WHEN OLD.v_text='' BEGIN ` + collectionFieldDelete + ` END;
`
	pgDDL := strings.ReplaceAll(collectionFieldDDL, "item_ref TEXT", `item_ref TEXT COLLATE "C"`) + `
CREATE OR REPLACE FUNCTION plugin_sync_collection_field() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP <> 'INSERT' AND OLD.v_text='' THEN
        ` + collectionFieldDelete + `
    END IF;
    IF TG_OP <> 'DELETE' AND NEW.v_text='' THEN
        ` + collectionFieldInsert + `
    END IF;
    RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS plugin_collection_field_sync ON plugin_item_fields;
CREATE TRIGGER plugin_collection_field_sync AFTER INSERT OR UPDATE OR DELETE ON plugin_item_fields
    FOR EACH ROW EXECUTE FUNCTION plugin_sync_collection_field();
`
	store.Register("pluginitems", 35, sqliteDDL)
	store.RegisterDialect("pluginitems", 35, store.Postgres, pgDDL)
	store.RegisterLocalTable("plugin_collection_fields")
	store.RegisterRestore("plugin_collection_fields", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreDialect(ctx) == store.Postgres {
				return store.RebuildPostgresRestoreTables(ctx, tx, []string{"plugin_collection_fields"},
					"TRUNCATE plugin_collection_fields", pgCollectionFieldRestore)
			}
			_, err := tx.ExecContext(ctx, "DELETE FROM plugin_collection_fields;"+collectionFieldRebuild)
			return err
		}, nil
	}, "plugin_collection_fields")
}

func init() {
	const indexes = `
CREATE INDEX IF NOT EXISTS plugin_collection_field_band_int ON plugin_collection_fields(collection_id,library_id,field,rating_level,v_int,item_ref);
CREATE INDEX IF NOT EXISTS plugin_collection_field_band_real ON plugin_collection_fields(collection_id,library_id,field,rating_level,v_real,item_ref);
`
	const initialize = `UPDATE plugin_collection_fields AS f SET rating_level=COALESCE((
	SELECT r.rating_level FROM plugin_collection_items r WHERE r.collection_id=f.collection_id AND r.item_ref=f.item_ref),0)`
	const refresh = `UPDATE plugin_collection_fields SET rating_level=NEW.rating_level
	WHERE collection_id=NEW.collection_id AND item_ref=NEW.item_ref;`
	const sqlite = `
CREATE TRIGGER IF NOT EXISTS plugin_collection_field_band_insert AFTER INSERT ON plugin_collection_fields BEGIN
	` + initialize + ` WHERE f.collection_id=NEW.collection_id AND f.item_ref=NEW.item_ref AND f.field=NEW.field AND f.v_int=NEW.v_int;
END;
CREATE TRIGGER IF NOT EXISTS plugin_collection_field_band_update AFTER UPDATE OF rating_level ON plugin_collection_items
	WHEN NEW.rating_level<>OLD.rating_level BEGIN ` + refresh + ` END;
`
	// SQLite trigger bodies require the update target's table name, not an alias.
	sqliteDDL := strings.ReplaceAll(strings.ReplaceAll(sqlite, "plugin_collection_fields AS f", "plugin_collection_fields"), "f.", "plugin_collection_fields.")
	const pg = `
CREATE OR REPLACE FUNCTION plugin_collection_field_band() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF TG_TABLE_NAME='plugin_collection_fields' THEN
		` + initialize + ` WHERE f.collection_id=NEW.collection_id AND f.item_ref=NEW.item_ref AND f.field=NEW.field AND f.v_int=NEW.v_int;
	ELSIF NEW.rating_level<>OLD.rating_level THEN
		` + refresh + `
	END IF;
	RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS plugin_collection_field_band_insert ON plugin_collection_fields;
CREATE TRIGGER plugin_collection_field_band_insert AFTER INSERT ON plugin_collection_fields FOR EACH ROW EXECUTE FUNCTION plugin_collection_field_band();
DROP TRIGGER IF EXISTS plugin_collection_field_band_update ON plugin_collection_items;
CREATE TRIGGER plugin_collection_field_band_update AFTER UPDATE OF rating_level ON plugin_collection_items FOR EACH ROW EXECUTE FUNCTION plugin_collection_field_band();
`
	store.Register("pluginitems", 42, `SELECT 1;`)
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		apply := func(ctx context.Context, tx *sql.Tx) error {
			if !hasColumnTx(ctx, tx, dialect, "plugin_collection_fields", "rating_level") {
				if _, err := tx.ExecContext(ctx, `ALTER TABLE plugin_collection_fields ADD COLUMN rating_level INTEGER NOT NULL DEFAULT 0`); err != nil {
					return err
				}
			}
			if dialect == store.Postgres {
				if err := analyzePostgresBackfill(ctx, tx, "plugin_collection_items", "plugin_collection_fields"); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, initialize); err != nil {
				return err
			}
			triggers := sqliteDDL
			if dialect == store.Postgres {
				triggers = pg
			}
			_, err := tx.ExecContext(ctx, indexes+triggers)
			return err
		}
		if dialect == store.SQLite {
			store.RegisterSQLiteApply("pluginitems", 42, apply)
		} else {
			store.RegisterPostgresApply("pluginitems", 42, apply)
		}
	}
}

func init() {
	// The integer score band is an index gate only. Exact score predicates
	// still run against the live parent after the candidate seek.
	const band = `COALESCE((SELECT
		CASE WHEN r.rating<CAST(r.rating AS INTEGER) THEN CAST(r.rating AS INTEGER)-1 ELSE CAST(r.rating AS INTEGER) END
		FROM plugin_collection_items r WHERE r.collection_id=plugin_collection_fields.collection_id AND r.item_ref=plugin_collection_fields.item_ref),0)`
	const initialize = `UPDATE plugin_collection_fields SET score_band=` + band
	const initializeOne = initialize + ` WHERE collection_id=NEW.collection_id AND item_ref=NEW.item_ref AND field=NEW.field AND v_int=NEW.v_int;`
	const refresh = initialize + ` WHERE collection_id=NEW.collection_id AND item_ref=NEW.item_ref;`
	const indexes = `
CREATE INDEX IF NOT EXISTS plugin_collection_field_score_int ON plugin_collection_fields(collection_id,library_id,field,score_band,v_int,item_ref);
CREATE INDEX IF NOT EXISTS plugin_collection_field_score_real ON plugin_collection_fields(collection_id,library_id,field,score_band,v_real,item_ref);
`
	const sqlite = `
CREATE TRIGGER IF NOT EXISTS plugin_collection_field_score_insert AFTER INSERT ON plugin_collection_fields BEGIN ` + initializeOne + ` END;
CREATE TRIGGER IF NOT EXISTS plugin_collection_field_score_update AFTER UPDATE OF rating ON plugin_collection_items
WHEN OLD.rating<>NEW.rating BEGIN ` + refresh + ` END;
`
	const pg = `
CREATE OR REPLACE FUNCTION plugin_collection_field_score() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF TG_TABLE_NAME='plugin_collection_fields' THEN ` + initializeOne + `
	ELSIF NEW.rating<>OLD.rating THEN ` + refresh + `
	END IF;
	RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS plugin_collection_field_score_insert ON plugin_collection_fields;
CREATE TRIGGER plugin_collection_field_score_insert AFTER INSERT ON plugin_collection_fields FOR EACH ROW EXECUTE FUNCTION plugin_collection_field_score();
DROP TRIGGER IF EXISTS plugin_collection_field_score_update ON plugin_collection_items;
CREATE TRIGGER plugin_collection_field_score_update AFTER UPDATE OF rating ON plugin_collection_items FOR EACH ROW EXECUTE FUNCTION plugin_collection_field_score();
`
	store.Register("pluginitems", 43, `SELECT 1;`)
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		apply := func(ctx context.Context, tx *sql.Tx) error {
			if !hasColumnTx(ctx, tx, dialect, "plugin_collection_fields", "score_band") {
				if _, err := tx.ExecContext(ctx, `ALTER TABLE plugin_collection_fields ADD COLUMN score_band INTEGER NOT NULL DEFAULT 0`); err != nil {
					return err
				}
			}
			if dialect == store.Postgres {
				if err := analyzePostgresBackfill(ctx, tx, "plugin_collection_items", "plugin_collection_fields"); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, initialize); err != nil {
				return err
			}
			triggers := sqlite
			if dialect == store.Postgres {
				triggers = pg
			}
			_, err := tx.ExecContext(ctx, indexes+triggers)
			return err
		}
		if dialect == store.SQLite {
			store.RegisterSQLiteApply("pluginitems", 43, apply)
		} else {
			store.RegisterPostgresApply("pluginitems", 43, apply)
		}
	}
}
