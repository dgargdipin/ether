package catalog

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/compactids"
	"github.com/braedonsaunders/ether/internal/store"
)

const xtreamCatalogRefs = `SELECT CAST(key AS TEXT) AS ref FROM catalog_titles WHERE type IN ('movie','show','season','episode')`

// RegisterXtreamIDs installs the catalogue-side migration for hosts serving Xtream.
func RegisterXtreamIDs() {
	// Xtream clients require positive signed 32-bit identities for all kinds
	// of VOD item. Assign those IDs as catalogue records arrive so an export
	// can use the same durable mapping as detail and playback without writing.
	store.RegisterAfter("xtream_catalog_ids", "catalog", "frontend_compact_ids")
	backfill := compactids.SeedXtreamSQL("item", xtreamCatalogRefs)
	store.Register("xtream_catalog_ids", 1, backfill+`
CREATE TRIGGER xtream_catalog_item_id AFTER INSERT ON catalog_titles
 WHEN NEW.type IN ('movie','show','season','episode') AND NOT EXISTS (
   SELECT 1 FROM frontend_compact_ids WHERE surface='xtream' AND kind='item' AND ref=CAST(NEW.key AS TEXT))
BEGIN
 SELECT RAISE(ABORT, 'Xtream item identity namespace exhausted') WHERE EXISTS (
   SELECT 1 FROM frontend_compact_id_counters WHERE surface='xtream' AND kind='item' AND last_id>=2147483647);
 UPDATE frontend_compact_id_counters SET last_id=last_id+1 WHERE surface='xtream' AND kind='item';
 INSERT INTO frontend_compact_ids(surface,kind,ref,id)
 SELECT 'xtream','item',CAST(NEW.key AS TEXT),last_id
 FROM frontend_compact_id_counters WHERE surface='xtream' AND kind='item';
END;
`)
	store.RegisterDialect("xtream_catalog_ids", 1, store.Postgres, backfill+`
CREATE FUNCTION xtream_catalog_item_id() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE allocated BIGINT;
BEGIN
 IF EXISTS (SELECT 1 FROM frontend_compact_ids WHERE surface='xtream' AND kind='item' AND ref=CAST(NEW.key AS TEXT)) THEN
   RETURN NULL;
 END IF;
 UPDATE frontend_compact_id_counters SET last_id=last_id
 WHERE surface='xtream' AND kind='item';
 IF NOT EXISTS (SELECT 1 FROM frontend_compact_ids WHERE surface='xtream' AND kind='item' AND ref=CAST(NEW.key AS TEXT)) THEN
   UPDATE frontend_compact_id_counters SET last_id=last_id+1
   WHERE surface='xtream' AND kind='item' AND last_id<2147483647 RETURNING last_id INTO allocated;
   IF NOT FOUND THEN RAISE EXCEPTION 'Xtream item identity namespace exhausted'; END IF;
   INSERT INTO frontend_compact_ids(surface,kind,ref,id) VALUES('xtream','item',CAST(NEW.key AS TEXT),allocated);
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER xtream_catalog_item_id AFTER INSERT ON catalog_titles
 FOR EACH ROW WHEN (NEW.type IN ('movie','show','season','episode')) EXECUTE FUNCTION xtream_catalog_item_id();
`)
	store.Register("xtream_catalog_ids", 2, "SELECT 1;")
	store.RegisterDialect("xtream_catalog_ids", 2, store.Postgres, `
CREATE FUNCTION catalog_allocate_xtream_items(keys BIGINT[]) RETURNS void LANGUAGE plpgsql AS $$
DECLARE refs TEXT[]; allocated BIGINT;
BEGIN
 IF NOT EXISTS (
  SELECT 1 FROM unnest(keys) AS k(key)
  WHERE (SELECT i.id FROM frontend_compact_ids i WHERE surface='xtream' AND kind='item' AND ref=k.key::text) IS NULL
 ) THEN RETURN; END IF;

 -- Use the same counter lock as the frontend allocator. Recheck after
 -- taking the lock so concurrent allocations keep their existing IDs.
 UPDATE frontend_compact_id_counters SET last_id=last_id WHERE surface='xtream' AND kind='item';
 SELECT array_agg(k.key::text ORDER BY k.position) INTO refs
 FROM unnest(keys) WITH ORDINALITY AS k(key,position)
 WHERE (SELECT i.id FROM frontend_compact_ids i WHERE surface='xtream' AND kind='item' AND ref=k.key::text) IS NULL;
 IF refs IS NULL THEN RETURN; END IF;
 UPDATE frontend_compact_id_counters SET last_id=last_id+cardinality(refs)
 WHERE surface='xtream' AND kind='item' AND last_id<=2147483647-cardinality(refs)
 RETURNING last_id INTO allocated;
 IF NOT FOUND THEN RAISE EXCEPTION 'Xtream item identity namespace exhausted'; END IF;
 INSERT INTO frontend_compact_ids(surface,kind,ref,id)
 SELECT 'xtream','item',r.ref,allocated-cardinality(refs)+r.position
 FROM unnest(refs) WITH ORDINALITY AS r(ref,position);
END $$;

CREATE OR REPLACE FUNCTION xtream_catalog_item_id() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF current_setting('ether.defer_xtream_items', true) IS DISTINCT FROM 'on' THEN
  PERFORM catalog_allocate_xtream_items(ARRAY(
   SELECT key FROM inserted_titles WHERE type IN ('movie','show','season','episode')
  ));
 END IF;
 RETURN NULL;
END $$;
DROP TRIGGER xtream_catalog_item_id ON catalog_titles;
CREATE TRIGGER xtream_catalog_item_id AFTER INSERT ON catalog_titles
 REFERENCING NEW TABLE AS inserted_titles FOR EACH STATEMENT EXECUTE FUNCTION xtream_catalog_item_id();
`)
}

type xtreamItemReservation struct {
	keys   []int64
	lastID int64
}

// Reserve IDs in one autocommitted statement before taking title locks. A
// mapping that appears concurrently leaves a gap in the range. Mappings are
// durable even when a title is deleted, so already mapped keys need no slot.
func (c *Catalog) reserveXtreamItems(ctx context.Context, titles []core.Title) (xtreamItemReservation, error) {
	var reservation xtreamItemReservation
	keys := make([]int64, len(titles))
	for i, t := range titles {
		keys[i] = int64(t.Key)
	}
	rows, err := c.db.QueryContext(ctx, `
WITH missing AS MATERIALIZED (
 SELECT k.key, min(k.position) AS position
 FROM unnest(?::bigint[]) WITH ORDINALITY AS k(key,position)
 WHERE (SELECT i.id FROM frontend_compact_ids i
        WHERE i.surface='xtream' AND i.kind='item' AND i.ref=k.key::text) IS NULL
 GROUP BY k.key
), needed AS (
 SELECT count(*) AS n FROM missing
), reserved AS (
 UPDATE frontend_compact_id_counters c SET last_id=c.last_id+needed.n
 FROM needed
 WHERE c.surface='xtream' AND c.kind='item' AND needed.n>0 AND c.last_id<=2147483647-needed.n
 RETURNING c.last_id
)
SELECT m.key, r.last_id FROM missing m LEFT JOIN reserved r ON true ORDER BY m.position`, keys)
	if err != nil {
		return xtreamItemReservation{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		var lastID sql.NullInt64
		if err := rows.Scan(&key, &lastID); err != nil {
			return xtreamItemReservation{}, err
		}
		if !lastID.Valid {
			return xtreamItemReservation{}, errors.New("Xtream item identity namespace exhausted")
		}
		reservation.keys = append(reservation.keys, key)
		reservation.lastID = lastID.Int64
	}
	// Consuming the result completes the implicit transaction before the
	// caller opens the title transaction.
	return reservation, rows.Err()
}

// Publish mappings with their title rows. If a concurrent writer already
// mapped the ref, keep that ID and leave the reserved slot unused.
func (r xtreamItemReservation) publish(ctx context.Context, tx *sql.Tx) error {
	if len(r.keys) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
INSERT INTO frontend_compact_ids(surface,kind,ref,id)
 SELECT 'xtream','item',k.key::text,?::bigint+k.position
 FROM unnest(?::bigint[]) WITH ORDINALITY AS k(key,position)
 JOIN catalog_titles t USING (key)
 WHERE t.type IN ('movie','show','season','episode')
 AND (SELECT i.id FROM frontend_compact_ids i
      WHERE i.surface='xtream' AND i.kind='item' AND i.ref=k.key::text) IS NULL
 ORDER BY k.key::text COLLATE "C"
 ON CONFLICT(surface,kind,ref) DO NOTHING`, r.lastID-int64(len(r.keys)), r.keys)
	return err
}

// SeedXtreamIDs restores protocol identities after a bulk fixture load that
// suspended catalogue triggers.
func (c *Catalog) SeedXtreamIDs(ctx context.Context) error {
	_, err := c.db.ExecContext(ctx, compactids.SeedXtreamSQL("item", xtreamCatalogRefs))
	return err
}
