package pluginitems

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const collectionRatingKeyVersion = 71

func pluginRatingKeySQL(seq string) string {
	return fmt.Sprintf("%d + %s", core.PluginKeyOffset, seq)
}

func collectionRatingKeySQL(partKey, sourceSeq string) string {
	return "CASE WHEN " + partKey + ">0 THEN " + partKey + " ELSE " + pluginRatingKeySQL(sourceSeq) + " END"
}

func backfillCollectionRatingKeys(ctx context.Context, tx *sql.Tx) error {
	const sourceSeq = `(SELECT i.seq FROM plugin_items i WHERE i.item_ref=r.source_ref)`
	_, err := tx.ExecContext(ctx, `UPDATE plugin_collection_items AS r SET rating_key=COALESCE(`+
		collectionRatingKeySQL("r.part_key", sourceSeq)+`,0)`)
	return err
}

func init() {
	// Standard kind items have no catalogue-ID contract. Their allocated
	// sequence is their stable identity, including for rows already stored.
	const searchComponent = "pluginitems_search_source_keys"
	store.RegisterAfter(searchComponent, "pluginitems")
	store.Register(searchComponent, 1, `CREATE VIEW plugin_search_items AS
		SELECT i.seq, `+pluginRatingKeySQL("i.seq")+` AS canonical_key FROM plugin_items i;`)

	// Keep the old migration receipt readable for databases and backups made
	// with the preview branch. Version 71 owns the schema on both engines.
	const legacyComponent = "pluginitems_rating_key_order"
	store.RegisterAfter(legacyComponent, "pluginitems")
	store.Register(legacyComponent, 1, "SELECT 1;")

	store.Register("pluginitems", collectionRatingKeyVersion, "SELECT 1;")
	store.RegisterSQLiteApply("pluginitems", collectionRatingKeyVersion, installCollectionRatingKeys(store.SQLite))
	store.RegisterPostgresApply("pluginitems", collectionRatingKeyVersion, installCollectionRatingKeys(store.Postgres))
	store.RegisterRestore(legacyComponent, func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		// From version 71 the dump carries each collection entry's rating
		// key, kept by the same projection writes that make a pick live.
		if store.RestoreSourceVersion(ctx, "pluginitems") >= collectionRatingKeyVersion {
			return nil, nil
		}
		return backfillCollectionRatingKeys, nil
	})
}

func installCollectionRatingKeys(dialect store.Dialect) func(context.Context, *sql.Tx) error {
	// A picked source can return with a new sequence. Set its key in the
	// existing projection write that makes the pick live again.
	update := collectionEntryUpdate(",\n    rating_key=" + collectionRatingKeySQL("part_key", "NEW.seq"))
	dropLegacyTrigger := `DROP TRIGGER IF EXISTS plugin_collection_rating_key_insert;`
	projection := sqlitePickedCollectionInsert(update)
	if dialect == store.Postgres {
		dropLegacyTrigger = `
DROP TRIGGER IF EXISTS plugin_collection_rating_key_insert ON plugin_items;
DROP FUNCTION IF EXISTS plugin_sync_collection_rating_key();
`
		projection = postgresCollectionEntrySync(update)
	}
	return func(ctx context.Context, tx *sql.Tx) error {
		// Catalogue inserts lock the source before updating its picks. Use
		// that order for the migration's DDL too.
		const sourceIndexes = `
CREATE INDEX IF NOT EXISTS plugin_items_library_seq ON plugin_items(library_id,seq);
CREATE INDEX IF NOT EXISTS plugin_items_parent_seq ON plugin_items(library_id,parent_ref,seq);
CREATE INDEX IF NOT EXISTS plugin_items_level_seq ON plugin_items(library_id,level,seq);
`
		if _, err := tx.ExecContext(ctx, dropLegacyTrigger+sourceIndexes); err != nil {
			return err
		}
		if !hasColumnTx(ctx, tx, dialect, "plugin_collection_items", "rating_key") {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE plugin_collection_items ADD COLUMN rating_key BIGINT NOT NULL DEFAULT 0`); err != nil {
				return err
			}
			if err := backfillCollectionRatingKeys(ctx, tx); err != nil {
				return err
			}
		}
		const collectionIndex = `
CREATE INDEX IF NOT EXISTS plugin_collection_rating_key_page ON plugin_collection_items(collection_id,library_id,rating_key) WHERE live=1;
`
		_, err := tx.ExecContext(ctx, collectionIndex+projection)
		return err
	}
}
