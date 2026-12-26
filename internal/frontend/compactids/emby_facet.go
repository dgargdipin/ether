package compactids

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// Catalog and plugin item triggers share the PostgreSQL allocator.
	const component = "frontend_compact_ids_emby_facet"
	store.RegisterAfter(component, "frontend_compact_ids")
	store.Register(component, 1, "")
	store.RegisterDialect(component, 1, store.Postgres, `
CREATE OR REPLACE FUNCTION emby_catalog_allocate_facet() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE reference TEXT; allocated BIGINT;
BEGIN
 reference := TG_ARGV[0] || ':' || (to_jsonb(NEW)->>TG_ARGV[1]);
 IF EXISTS (SELECT 1 FROM frontend_compact_ids
  WHERE surface='emby' AND kind='facet-named' AND ref=reference) THEN RETURN NULL; END IF;
 UPDATE frontend_compact_id_counters SET last_id=last_id WHERE surface='emby' AND kind='facet-named';
 IF NOT EXISTS (SELECT 1 FROM frontend_compact_ids
  WHERE surface='emby' AND kind='facet-named' AND ref=reference) THEN
  UPDATE frontend_compact_id_counters SET last_id=last_id+1
  WHERE surface='emby' AND kind='facet-named' AND last_id<2147483647 RETURNING last_id INTO allocated;
  IF NOT FOUND THEN RAISE EXCEPTION 'Emby facet identity namespace exhausted'; END IF;
  INSERT INTO frontend_compact_ids(surface,kind,ref,id) VALUES('emby','facet-named',reference,allocated);
 END IF;
 RETURN NULL;
END $$;
`)

	// Version 2 (#1729): a write that published a new genre, studio or
	// keyword took the namespace counter row and held it to commit, so
	// catalogue writers that each met a new keyword queued on one row,
	// and deadlocked when they also waited on each other's titles. The
	// trigger now queues the name (emby_facet_pending), and the fold
	// numbers it after the writer commits (FoldEmbyFacets). Until then the
	// Emby frontend serves the name's fallback ID, which resolves to the
	// same facet.
	store.Register(component, 2, "")
	store.RegisterDialect(component, 2, store.Postgres, `
CREATE TABLE emby_facet_pending(ref TEXT NOT NULL);
CREATE OR REPLACE FUNCTION emby_catalog_allocate_facet() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE reference TEXT;
BEGIN
 reference := TG_ARGV[0] || ':' || (to_jsonb(NEW)->>TG_ARGV[1]);
 IF NOT EXISTS (SELECT 1 FROM frontend_compact_ids
  WHERE surface='emby' AND kind='facet-named' AND ref=reference) THEN
  INSERT INTO emby_facet_pending(ref) VALUES(reference);
  PERFORM catalog_queue_commit(current_schema());
 END IF;
 RETURN NULL;
END $$;
CREATE FUNCTION emby_facet_fold(batch_limit INTEGER) RETURNS INTEGER LANGUAGE plpgsql AS $$
DECLARE claimed tid[]; refs TEXT[]; reference TEXT; allocated BIGINT;
BEGIN
 SELECT ARRAY(SELECT ctid FROM emby_facet_pending LIMIT batch_limit FOR UPDATE SKIP LOCKED) INTO claimed;
 IF cardinality(claimed)=0 THEN
  RETURN 0;
 END IF;
 WITH taken AS (DELETE FROM emby_facet_pending WHERE ctid=ANY(claimed) RETURNING ref)
 SELECT array_agg(DISTINCT ref ORDER BY ref) INTO refs FROM taken;
 UPDATE frontend_compact_id_counters SET last_id=last_id WHERE surface='emby' AND kind='facet-named';
 FOREACH reference IN ARRAY refs LOOP
  IF NOT EXISTS (SELECT 1 FROM frontend_compact_ids
   WHERE surface='emby' AND kind='facet-named' AND ref=reference) THEN
   UPDATE frontend_compact_id_counters SET last_id=last_id+1
   WHERE surface='emby' AND kind='facet-named' AND last_id<2147483647 RETURNING last_id INTO allocated;
   IF NOT FOUND THEN RAISE EXCEPTION 'Emby facet identity namespace exhausted'; END IF;
   INSERT INTO frontend_compact_ids(surface,kind,ref,id) VALUES('emby','facet-named',reference,allocated);
  END IF;
 END LOOP;
 RETURN cardinality(claimed);
END $$;
`)
	store.RegisterAfterVersion(component, 2, "catalog_browse_invalidation", 3)
	// The queue holds the last few moments of writes and is not backed up.
	// A name queued when the backup ran keeps its fallback ID until a
	// catalogue write publishes it again.
	store.RegisterLocalTable("emby_facet_pending")
	store.RegisterRestore("emby_facet_pending", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return nil, nil
	}, "emby_facet_pending")
}

// EmbyFacetFoldBatch bounds the queued names one fold numbers.
const EmbyFacetFoldBatch = 1024

// FoldEmbyFacets numbers the facet names committed writes queued
// (PostgreSQL). It reports false when the queue is not installed.
func FoldEmbyFacets(ctx context.Context, db *sql.DB) (int, bool, error) {
	var installed bool
	if err := db.QueryRowContext(ctx, `SELECT to_regproc('emby_facet_fold') IS NOT NULL`).Scan(&installed); err != nil || !installed {
		return 0, false, err
	}
	var n int
	err := db.QueryRowContext(ctx, `SELECT emby_facet_fold(?)`, EmbyFacetFoldBatch).Scan(&n)
	return n, true, err
}
