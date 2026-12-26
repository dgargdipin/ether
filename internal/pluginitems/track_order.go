package pluginitems

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// TrackOrderKey packs parent, normalized disc and track position into one
// index key. References cannot contain '!', which sorts before ID characters.
func TrackOrderKey(item core.KindItem, parent string) string {
	position, _ := extractIndexAndDisplay(item)
	return fmt.Sprintf("%s!%019d%019d", parent, max(1, extractDiscNumber(item)), max(0, position))
}

const refreshCollectionTrackOrder = `UPDATE plugin_collection_items SET track_order=NEW.track_order WHERE source_ref=NEW.item_ref;`

func init() {
	const version = 58
	store.Register("pluginitems", version, "SELECT 1;")
	store.RegisterSQLiteApply("pluginitems", version, installTrackOrder(store.SQLite, "", `
CREATE TRIGGER IF NOT EXISTS plugin_collection_track_order_insert AFTER INSERT ON plugin_items
WHEN EXISTS (SELECT 1 FROM plugin_collection_items WHERE source_ref=NEW.item_ref)
BEGIN `+refreshCollectionTrackOrder+` END;
CREATE TRIGGER IF NOT EXISTS plugin_collection_track_order_change AFTER UPDATE OF track_order ON plugin_items
WHEN OLD.track_order<>NEW.track_order
BEGIN `+refreshCollectionTrackOrder+` END;
`))
	store.RegisterPostgresApply("pluginitems", version, installTrackOrder(store.Postgres, ` COLLATE "C"`, `
CREATE OR REPLACE FUNCTION plugin_sync_collection_track_order() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='INSERT' OR OLD.track_order<>NEW.track_order THEN
        `+refreshCollectionTrackOrder+`
    END IF;
    RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS plugin_collection_track_order_sync ON plugin_items;
CREATE TRIGGER plugin_collection_track_order_sync AFTER INSERT OR UPDATE OF track_order ON plugin_items
FOR EACH ROW EXECUTE FUNCTION plugin_sync_collection_track_order();
`))
	store.RegisterRestore("pluginitems_track_order", func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		// A dump from version 58 on carries every item's track order, kept
		// by the writers and the collection triggers. Only an older dump
		// needs it computed.
		if store.RestoreSourceVersion(ctx, "pluginitems") >= version {
			return nil, nil
		}
		return backfillTrackOrder, nil
	})
}

func installTrackOrder(dialect store.Dialect, collation, triggers string) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		for _, table := range []string{"plugin_items", "plugin_collection_items"} {
			if !hasColumnTx(ctx, tx, dialect, table, "track_order") {
				if _, err := tx.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN track_order TEXT"+collation+" NOT NULL DEFAULT ''"); err != nil {
					return err
				}
			}
		}
		if dialect == store.Postgres {
			if err := analyzePostgresBackfill(ctx, tx, "plugin_items", "plugin_collection_items"); err != nil {
				return err
			}
		}
		if err := backfillTrackOrder(ctx, tx); err != nil {
			return err
		}
		for _, dir := range []string{"asc", "desc"} {
			for _, scope := range []struct{ name, columns string }{
				{"plugin_items", "library_id"},
				{"plugin_items_level", "library_id,level"},
				{"plugin_items_children", "library_id,parent_ref"},
			} {
				ddl := fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s_track_order_%s ON plugin_items(%s,track_order %s,item_ref %s)",
					scope.name, dir, scope.columns, dir, dir)
				if _, err := tx.ExecContext(ctx, store.WithoutRetired(dialect, ddl)); err != nil {
					return err
				}
			}
			for _, scope := range []struct{ name, columns string }{
				{"plugin_collection", "collection_id,library_id"},
				{"plugin_collection_rating", "collection_id,library_id,rating_level"},
				{"plugin_collection_score", "collection_id,library_id,score_band"},
			} {
				if _, err := tx.ExecContext(ctx, fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s_track_order_%s ON plugin_collection_items(%s,track_order %s,item_ref %s) WHERE live=1",
					scope.name, dir, scope.columns, dir, dir)); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, triggers+collectionRankSchema(dialect, true, true)); err != nil {
			return err
		}
		return seedCollectionRanks(ctx, tx, dialect, true)
	}
}

func backfillTrackOrder(ctx context.Context, tx *sql.Tx) error {
	const batchSize = 500
	cursor := ""
	for {
		rows, err := tx.QueryContext(ctx, "SELECT "+itemColsBeforeFlags+", 0 FROM plugin_items WHERE item_ref > ? AND track_order='' ORDER BY item_ref LIMIT ?", cursor, batchSize)
		if err != nil {
			return err
		}
		var items []core.KindItem
		for rows.Next() {
			item, _, _, err := scanItemRow(rows)
			if err != nil {
				rows.Close()
				return err
			}
			items = append(items, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(items) > 0 {
			args := make([]any, 0, 2*len(items))
			for _, item := range items {
				args = append(args, string(item.Ref), storedTrackOrder(item))
			}
			values := strings.TrimSuffix(strings.Repeat("(CAST(? AS TEXT),CAST(? AS TEXT)),", len(items)), ",")
			if _, err := tx.ExecContext(ctx, `WITH orders(ref, sort_key) AS (VALUES `+values+`)
				UPDATE plugin_items AS i SET track_order=orders.sort_key
				FROM orders WHERE i.item_ref=orders.ref`, args...); err != nil {
				return err
			}
			cursor = string(items[len(items)-1].Ref)
		}
		if len(items) < batchSize {
			break
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE plugin_collection_items AS r SET track_order=COALESCE(
		(SELECT i.track_order FROM plugin_items i WHERE i.item_ref=r.source_ref),'') WHERE r.track_order=''`)
	return err
}

func storedTrackOrder(item core.KindItem) string {
	if item.TrackOrder != "" {
		return item.TrackOrder
	}
	var parent string
	if item.ParentID != "" {
		pluginID, kind, _, _ := item.Ref.Parse()
		parent = string(core.NewItemRef(pluginID, kind, item.ParentID))
	}
	return TrackOrderKey(item, parent)
}
