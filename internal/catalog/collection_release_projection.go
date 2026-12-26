package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// RegisterCollectionReleaseProjection installs the release projection when
// the collections component is available. A plain collection enters the
// directory when its first non-adult member releases. The projection stores
// that instant and cumulative counts for each owner and media type. Reads
// seek the last count at or before the catalogue clock.
func RegisterCollectionReleaseProjection() {
	const component = "collections_release_counts"
	store.RegisterAfter(component, "collections_member_lookup", "catalog")
	store.RegisterLocalTable("collections_release_projection")
	store.RegisterLocalTable("collections_release_totals")
	store.RegisterLocalTable("collections_release_lock")
	store.RegisterLocalTable("collections_release_pending")
	store.RegisterLocalTable("collections_release_spec_pending")
	store.RegisterRestore(component, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return restoreCollectionReleaseProjection, nil
	}, "collections_release_projection", "collections_release_totals", "collections_release_pending", "collections_release_spec_pending",
		"collections_scope_projection", "collections_scope_totals")
	const schema = `
CREATE TABLE collections_release_projection(id BIGINT PRIMARY KEY,owner_user_id BIGINT NOT NULL,browse_type TEXT NOT NULL,release_at BIGINT);
CREATE TABLE collections_release_totals(owner_user_id BIGINT NOT NULL,browse_type TEXT NOT NULL,release_at BIGINT NOT NULL,total BIGINT NOT NULL,
 PRIMARY KEY(owner_user_id,browse_type,release_at));
CREATE TABLE collections_release_lock(id BIGINT PRIMARY KEY);
INSERT INTO collections_release_lock VALUES(1);
CREATE VIEW collections_release_source AS
 SELECT s.id,s.owner_user_id,s.browse_type,
 CASE WHEN s.browse_mode=1 AND s.build_hash<>'' AND s.last_built_at<>0 THEN (
  SELECT MIN(CASE WHEN t.release_known<>1 THEN h.earliest_ts
   WHEN h.earliest_ts IS NULL OR t.released_ts<=h.earliest_ts THEN t.released_ts ELSE h.earliest_ts END)
  FROM collections_members cm JOIN catalog_titles t ON t.key=cm.key
  LEFT JOIN catalog_home_release h ON t.type='movie' AND h.key=t.key AND h.checked<>0 AND h.earliest_ts<>0
  WHERE cm.spec_id=s.id AND t.adult=0
 ) END AS release_at FROM collections_specs s;
`
	refresh := collectionReleaseRefresh
	// Create the break at the affected timestamp, then shift the suffix.
	// Keep only breakpoints that still have a collection entering there.
	delta := func(record, operation string) string {
		media := record + ".browse_type"
		owner := record + ".owner_user_id"
		at := record + ".release_at"
		var sql strings.Builder
		for _, typ := range []string{media, "'*'"} {
			key := "owner_user_id=" + owner + " AND browse_type=" + typ
			if operation == "+1" {
				sql.WriteString(`INSERT INTO collections_release_totals
 SELECT ` + owner + "," + typ + "," + at + `,COALESCE((SELECT total FROM collections_release_totals WHERE ` +
					key + " AND release_at<" + at + " ORDER BY release_at DESC LIMIT 1),0) WHERE " + at + ` IS NOT NULL
 ON CONFLICT(owner_user_id,browse_type,release_at) DO NOTHING;
`)
			}
			sql.WriteString("UPDATE collections_release_totals SET total=total" + operation + " WHERE " + key + " AND release_at>=" + at + ";\n")
			if operation == "-1" {
				sql.WriteString("DELETE FROM collections_release_totals WHERE " + key + " AND release_at=" + at +
					" AND NOT EXISTS(SELECT 1 FROM collections_release_projection p WHERE p.owner_user_id=" + owner +
					" AND p.release_at=" + at + " AND (" + typ + "='*' OR p.browse_type=" + typ + "));\n")
			}
		}
		return sql.String()
	}
	add, remove := delta("new", "+1"), delta("old", "-1")
	const removeSpec = "DELETE FROM collections_release_projection WHERE id=old.id;"
	const specColumns = "owner_user_id,browse_type,browse_mode,last_built_at,build_hash"
	memberRefresh := func(key string) string {
		return "id IN (SELECT spec_id FROM collections_members WHERE key=" + key + ")"
	}
	const removeProjectionIndex = `
CREATE INDEX collections_release_projection_at ON collections_release_projection(owner_user_id,release_at,browse_type);
`
	sqlite := schema + removeProjectionIndex + `
CREATE TRIGGER collections_release_add AFTER INSERT ON collections_release_projection BEGIN ` + add + ` END;
CREATE TRIGGER collections_release_remove AFTER DELETE ON collections_release_projection BEGIN ` + remove + ` END;
CREATE TRIGGER collections_release_change AFTER UPDATE ON collections_release_projection BEGIN ` + remove + add + ` END;
CREATE TRIGGER collections_release_spec_add AFTER INSERT ON collections_specs BEGIN ` + refresh("id=new.id") + ` END;
CREATE TRIGGER collections_release_spec_change AFTER UPDATE OF ` + specColumns + ` ON collections_specs BEGIN ` + refresh("id=new.id") + ` END;
CREATE TRIGGER collections_release_spec_remove AFTER DELETE ON collections_specs BEGIN ` + removeSpec + ` END;
CREATE TRIGGER collections_release_member_add AFTER INSERT ON collections_members BEGIN ` + refresh("id=new.spec_id") + ` END;
CREATE TRIGGER collections_release_member_remove AFTER DELETE ON collections_members BEGIN ` + refresh("id=old.spec_id") + ` END;
CREATE TRIGGER collections_release_member_change AFTER UPDATE OF spec_id,key ON collections_members BEGIN ` + refresh("id IN (old.spec_id,new.spec_id)") + ` END;
`
	for _, row := range []struct{ table, update, change string }{
		{"catalog_titles", "type,adult,released_ts", "old.type IS DISTINCT FROM new.type OR old.adult IS DISTINCT FROM new.adult OR old.released_ts IS DISTINCT FROM new.released_ts"},
		{"catalog_home_release", "checked,earliest_ts", "(old.checked=0) IS DISTINCT FROM (new.checked=0) OR old.earliest_ts IS DISTINCT FROM new.earliest_ts"},
	} {
		prefix := "collections_release_" + row.table
		sqlite += "CREATE TRIGGER " + prefix + "_add AFTER INSERT ON " + row.table + " BEGIN " + refresh(memberRefresh("new.key")) + " END;\n"
		sqlite += "CREATE TRIGGER " + prefix + "_remove AFTER DELETE ON " + row.table + " BEGIN " + refresh(memberRefresh("old.key")) + " END;\n"
		sqlite += "CREATE TRIGGER " + prefix + "_change AFTER UPDATE OF " + row.update + " ON " + row.table + " WHEN " + row.change + " BEGIN " + refresh(memberRefresh("new.key")) + " END;\n"
	}
	// Projecting a collection reads its members, so the collections already
	// there are projected after the server listens, a range at a time;
	// OwnedCollectionSelection reads the members until then.
	pending := store.BackfillPending(collectionReleaseBackfill)
	store.Register(component, 1, sqlite+pending)
	projectRange := refresh("id IN (SELECT id FROM collections_specs WHERE $range)")
	const lock = "SELECT id INTO locked FROM collections_release_lock WHERE id=1 FOR UPDATE;"
	pg := `
LOCK TABLE catalog_titles, catalog_home_release, collections_specs, collections_members IN SHARE ROW EXCLUSIVE MODE;
` + schema + removeProjectionIndex + `
CREATE FUNCTION collections_release_delta() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP<>'INSERT' THEN ` + remove + ` END IF;
 IF TG_OP<>'DELETE' THEN ` + add + ` END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER collections_release_delta AFTER INSERT OR UPDATE OR DELETE ON collections_release_projection
 FOR EACH ROW EXECUTE FUNCTION collections_release_delta();
CREATE FUNCTION collections_release_spec_refresh() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE locked BIGINT;
BEGIN
 ` + lock + `
 IF TG_OP='DELETE' THEN ` + removeSpec + ` ELSE ` + refresh("id=new.id") + ` END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER collections_release_spec_refresh AFTER INSERT OR DELETE OR UPDATE OF ` + specColumns + ` ON collections_specs
 FOR EACH ROW EXECUTE FUNCTION collections_release_spec_refresh();
CREATE FUNCTION collections_release_member_refresh() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE locked BIGINT;
BEGIN
 ` + lock + `
 IF TG_OP='DELETE' THEN ` + refresh("id=old.spec_id") + `
 ELSIF TG_OP='INSERT' THEN ` + refresh("id=new.spec_id") + `
 ELSE ` + refresh("id IN (old.spec_id,new.spec_id)") + ` END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER collections_release_member_refresh AFTER INSERT OR DELETE OR UPDATE OF spec_id,key ON collections_members
 FOR EACH ROW EXECUTE FUNCTION collections_release_member_refresh();
CREATE FUNCTION collections_release_catalog_refresh() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE changed_key BIGINT; locked BIGINT;
BEGIN
 IF TG_OP='DELETE' THEN changed_key:=old.key; ELSE changed_key:=new.key; END IF;
 ` + lock + `
 IF EXISTS(SELECT 1 FROM collections_members WHERE key=changed_key) THEN
  ` + refresh(memberRefresh("changed_key")) + `
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER collections_release_catalog_title AFTER INSERT OR DELETE OR UPDATE OF type,adult,released_ts ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION collections_release_catalog_refresh();
CREATE TRIGGER collections_release_catalog_home AFTER INSERT OR DELETE OR UPDATE OF checked,earliest_ts ON catalog_home_release
 FOR EACH ROW EXECUTE FUNCTION collections_release_catalog_refresh();
`
	store.RegisterDialect(component, 1, store.Postgres, pg+pending)
	store.RegisterRangeBackfill(collectionReleaseBackfill, component, 1, "collections_specs", "id", collectionReleaseChunk,
		[]string{projectRange},
		// The projection's triggers take the lock row before they refresh a
		// collection; so does a chunk, so each sees what the other wrote.
		[]string{"SELECT id FROM collections_release_lock WHERE id=1 FOR UPDATE", projectRange})

	// Version 2 (#1729): a title or release write queues the key instead
	// of taking collections_release_lock from a catalog_titles row trigger.
	// That lock serialised every catalogue writer that touched a collection
	// member, held to its commit, so a sync chunk waited on a scan until
	// its retry budget ran out. The fold (foldCollectionReleases) refreshes
	// the queued members' collections after the writer commits, under the
	// lock the collection writers still take. Readers apply the queue
	// (collectionReleasePendingSpecs).
	store.Register(component, 2, "SELECT 1;")
	store.RegisterDialect(component, 2, store.Postgres, `
CREATE TABLE collections_release_pending(key BIGINT NOT NULL);
CREATE OR REPLACE FUNCTION collections_release_catalog_refresh() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE changed_key BIGINT;
BEGIN
 IF TG_OP='DELETE' THEN changed_key:=old.key; ELSE changed_key:=new.key; END IF;
 IF EXISTS(SELECT 1 FROM collections_members WHERE key=changed_key) THEN
  INSERT INTO collections_release_pending(key) VALUES(changed_key);
  PERFORM catalog_queue_commit(current_schema());
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION collections_release_fold(batch_limit INTEGER) RETURNS INTEGER LANGUAGE plpgsql AS $$
DECLARE locked BIGINT; claimed tid[]; changed BIGINT[];
BEGIN
 `+lock+`
 SELECT ARRAY(SELECT ctid FROM collections_release_pending LIMIT batch_limit FOR UPDATE SKIP LOCKED) INTO claimed;
 IF cardinality(claimed)=0 THEN
  RETURN 0;
 END IF;
 WITH taken AS (DELETE FROM collections_release_pending WHERE ctid=ANY(claimed) RETURNING key)
 SELECT array_agg(DISTINCT key) INTO changed FROM taken;
 `+refresh("id IN (SELECT spec_id FROM collections_members WHERE key=ANY(changed))")+`
 RETURN cardinality(claimed);
END $$;
`)
	store.RegisterAfterVersion(component, 2, "catalog_browse_invalidation", 3)

	// Version 3: a member or title write queues the collection instead of
	// recomputing it. Each refresh reads every member of its collection,
	// so a build that stored N members ran N refreshes of N members: 39.7 s
	// of writer for a 2,160-title build. The queued collections are
	// refreshed once each: on SQLite in the same transaction just before
	// it commits (registerSQLiteCollectionReleaseQueue), on PostgreSQL by
	// the fold after it commits, while readers apply the queue.
	sqliteQueue := func(spec string) string {
		return "INSERT INTO collections_release_spec_pending(spec_id) VALUES(" + spec + ")" + sqliteQueueSpecConflict
	}
	sqliteQueueMembers := func(key string) string {
		return "INSERT INTO collections_release_spec_pending(spec_id) SELECT spec_id FROM collections_members WHERE key=" + key +
			sqliteQueueSpecConflict
	}
	sqliteV3 := `
CREATE TABLE collections_release_spec_pending(spec_id INTEGER PRIMARY KEY);
DROP TRIGGER collections_release_member_add;
DROP TRIGGER collections_release_member_remove;
DROP TRIGGER collections_release_member_change;
CREATE TRIGGER collections_release_member_add AFTER INSERT ON collections_members BEGIN ` + sqliteQueue("new.spec_id") + ` END;
CREATE TRIGGER collections_release_member_remove AFTER DELETE ON collections_members BEGIN ` + sqliteQueue("old.spec_id") + ` END;
CREATE TRIGGER collections_release_member_change AFTER UPDATE OF spec_id,key ON collections_members BEGIN ` +
		sqliteQueue("old.spec_id") + sqliteQueue("new.spec_id") + ` END;
`
	for _, row := range []struct{ table, update, change string }{
		{"catalog_titles", "type,adult,released_ts", "old.type IS DISTINCT FROM new.type OR old.adult IS DISTINCT FROM new.adult OR old.released_ts IS DISTINCT FROM new.released_ts"},
		{"catalog_home_release", "checked,earliest_ts", "(old.checked=0) IS DISTINCT FROM (new.checked=0) OR old.earliest_ts IS DISTINCT FROM new.earliest_ts"},
	} {
		prefix := "collections_release_" + row.table
		sqliteV3 += "DROP TRIGGER " + prefix + "_add;\nDROP TRIGGER " + prefix + "_remove;\nDROP TRIGGER " + prefix + "_change;\n"
		sqliteV3 += "CREATE TRIGGER " + prefix + "_add AFTER INSERT ON " + row.table + " BEGIN " + sqliteQueueMembers("new.key") + " END;\n"
		sqliteV3 += "CREATE TRIGGER " + prefix + "_remove AFTER DELETE ON " + row.table + " BEGIN " + sqliteQueueMembers("old.key") + " END;\n"
		sqliteV3 += "CREATE TRIGGER " + prefix + "_change AFTER UPDATE OF " + row.update + " ON " + row.table + " WHEN " + row.change +
			" BEGIN " + sqliteQueueMembers("new.key") + " END;\n"
	}
	store.Register(component, 3, sqliteV3)
	// Each transaction queues a collection once (the key holds its xid),
	// and two transactions never wait on each other's entry.
	const pgQueue = "INSERT INTO collections_release_spec_pending(spec_id,xid) VALUES(%s,txid_current()) ON CONFLICT DO NOTHING;"
	store.RegisterDialect(component, 3, store.Postgres, `
CREATE TABLE collections_release_spec_pending(spec_id BIGINT NOT NULL, xid BIGINT NOT NULL, PRIMARY KEY(spec_id,xid));
CREATE OR REPLACE FUNCTION collections_release_member_refresh() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP<>'INSERT' THEN `+fmt.Sprintf(pgQueue, "old.spec_id")+` END IF;
 IF TG_OP<>'DELETE' THEN `+fmt.Sprintf(pgQueue, "new.spec_id")+` END IF;
 PERFORM catalog_queue_commit(current_schema());
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION collections_release_fold(batch_limit INTEGER) RETURNS INTEGER LANGUAGE plpgsql AS $$
DECLARE locked BIGINT; claimed tid[]; claimed_specs tid[]; changed BIGINT[]; specs BIGINT[];
BEGIN
 `+lock+`
 SELECT ARRAY(SELECT ctid FROM collections_release_pending LIMIT batch_limit FOR UPDATE SKIP LOCKED) INTO claimed;
 SELECT ARRAY(SELECT ctid FROM collections_release_spec_pending LIMIT batch_limit FOR UPDATE SKIP LOCKED) INTO claimed_specs;
 IF cardinality(claimed)=0 AND cardinality(claimed_specs)=0 THEN
  RETURN 0;
 END IF;
 WITH taken AS (DELETE FROM collections_release_pending WHERE ctid=ANY(claimed) RETURNING key)
 SELECT array_agg(DISTINCT key) INTO changed FROM taken;
 WITH taken AS (DELETE FROM collections_release_spec_pending WHERE ctid=ANY(claimed_specs) RETURNING spec_id)
 SELECT array_agg(DISTINCT spec_id) INTO specs FROM taken;
 `+refresh("id=ANY(ARRAY(SELECT spec_id FROM collections_members WHERE key=ANY(changed)) || COALESCE(specs,'{}'))")+`
 RETURN GREATEST(cardinality(claimed),cardinality(claimed_specs));
END $$;
`)
	store.RegisterAfterVersion(component, 3, "catalog_browse_invalidation", 3)
	registerSQLiteCollectionReleaseQueue()
	registerCollectionScope()
}

// sqliteQueueSpecConflict rewrites a collection that is already queued, so
// that a connection's own copy of the queue still records it.
const sqliteQueueSpecConflict = " ON CONFLICT(spec_id) DO UPDATE SET spec_id=excluded.spec_id;"

// collectionReleaseRefresh recomputes the projection of the collections
// predicate selects. Each one reads all of its members, so it runs once per
// collection a write changed, never once per member row (#1729).
func collectionReleaseRefresh(predicate string) string {
	return `INSERT INTO collections_release_projection
 SELECT id,owner_user_id,browse_type,release_at FROM collections_release_source WHERE ` + predicate + `
 ON CONFLICT(id) DO UPDATE SET owner_user_id=excluded.owner_user_id,browse_type=excluded.browse_type,release_at=excluded.release_at
 WHERE collections_release_projection.owner_user_id IS DISTINCT FROM excluded.owner_user_id
 OR collections_release_projection.browse_type IS DISTINCT FROM excluded.browse_type
 OR collections_release_projection.release_at IS DISTINCT FROM excluded.release_at;`
}

const (
	collectionReleaseRemoveSpec = "DELETE FROM collections_release_projection WHERE id=old.id;"
	collectionReleaseLock       = "SELECT id INTO locked FROM collections_release_lock WHERE id=1 FOR UPDATE;"
)

type collectionReleaseCatalogRow struct{ table, update, change string }

// collectionReleaseCatalogRows are the catalogue writes that refresh the
// collections holding the written title. With scope, titles also refresh on
// the flags the scope projection reads.
func collectionReleaseCatalogRows(scope bool) []collectionReleaseCatalogRow {
	title := collectionReleaseCatalogRow{"catalog_titles", "type,adult,released_ts",
		"old.type IS DISTINCT FROM new.type OR old.adult IS DISTINCT FROM new.adult OR old.released_ts IS DISTINCT FROM new.released_ts"}
	if scope {
		title.update = "type,browsable,adult,release_known,released_ts"
		title.change += " OR old.browsable IS DISTINCT FROM new.browsable OR old.release_known IS DISTINCT FROM new.release_known"
	}
	return []collectionReleaseCatalogRow{title,
		{"catalog_home_release", "checked,earliest_ts", "(old.checked=0) IS DISTINCT FROM (new.checked=0) OR old.earliest_ts IS DISTINCT FROM new.earliest_ts"},
	}
}

// collectionReleasePendingSpecs selects the collections whose projection
// waits on queued title keys or member writes (PostgreSQL only). The
// queues hold the writes of the last few moments, so the join stays small.
const collectionReleasePendingSpecs = `SELECT cm.spec_id FROM collections_release_pending q JOIN collections_members cm ON cm.key=q.key
	UNION ALL SELECT spec_id FROM collections_release_spec_pending`

// collectionReleaseFoldPostgres is the fold of version 3: it takes a batch
// of queued title keys and collections, then runs refresh once over the
// collections they reach. The scope projection's versions replace it with
// one that also refreshes the scope rows (collectionScopeRefreshPostgres).
func collectionReleaseFoldPostgres(refresh func(predicate string) string) string {
	return `CREATE OR REPLACE FUNCTION collections_release_fold(batch_limit INTEGER) RETURNS INTEGER LANGUAGE plpgsql AS $$
DECLARE locked BIGINT; claimed tid[]; claimed_specs tid[]; changed BIGINT[]; specs BIGINT[];
BEGIN
 ` + collectionReleaseLock + `
 SELECT ARRAY(SELECT ctid FROM collections_release_pending LIMIT batch_limit FOR UPDATE SKIP LOCKED) INTO claimed;
 SELECT ARRAY(SELECT ctid FROM collections_release_spec_pending LIMIT batch_limit FOR UPDATE SKIP LOCKED) INTO claimed_specs;
 IF cardinality(claimed)=0 AND cardinality(claimed_specs)=0 THEN
  RETURN 0;
 END IF;
 WITH taken AS (DELETE FROM collections_release_pending WHERE ctid=ANY(claimed) RETURNING key)
 SELECT array_agg(DISTINCT key) INTO changed FROM taken;
 WITH taken AS (DELETE FROM collections_release_spec_pending WHERE ctid=ANY(claimed_specs) RETURNING spec_id)
 SELECT array_agg(DISTINCT spec_id) INTO specs FROM taken;
 ` + refresh(collectionReleaseFoldSpecs) + `
 RETURN GREATEST(cardinality(claimed),cardinality(claimed_specs));
END $$;
`
}

// collectionReleaseFoldSpecs selects the collections a fold refreshes.
const collectionReleaseFoldSpecs = "id=ANY(ARRAY(SELECT spec_id FROM collections_members WHERE key=ANY(changed)) || COALESCE(specs,'{}'))"

// collectionReleaseFoldBatch bounds the queued keys one fold moves.
const collectionReleaseFoldBatch = 1024

// foldCollectionReleases refreshes the collections of queued title keys
// and member writes.
// It reports false when the projection is not installed.
func foldCollectionReleases(ctx context.Context, db *sql.DB) (int, bool, error) {
	var installed bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('collections_release_pending') IS NOT NULL`).Scan(&installed); err != nil || !installed {
		return 0, false, err
	}
	var n int
	err := db.QueryRowContext(ctx, `SELECT collections_release_fold(?)`, collectionReleaseFoldBatch).Scan(&n)
	return n, true, err
}

// collectionReleaseBackfill projects the collections a server held when it
// installed the projection.
const collectionReleaseBackfill = "collections_release_counts_backfill"

// collectionReleaseChunk is the most collections a chunk projects. Each
// projected collection shifts the later breakpoints of its owner's totals.
const collectionReleaseChunk = 500

// collectionReleaseTotalsSQL builds what the projection's delta triggers
// keep: for each owner and media type, and for the owner's '*' row, a
// breakpoint at each release instant holding how many collections entered
// at or before it.
const collectionReleaseTotalsSQL = `INSERT INTO collections_release_totals(owner_user_id,browse_type,release_at,total)
 SELECT owner_user_id,browse_type,release_at,SUM(SUM(n)) OVER (PARTITION BY owner_user_id,browse_type ORDER BY release_at)
 FROM (
  SELECT owner_user_id,browse_type,release_at,COUNT(*) AS n FROM collections_release_projection
  WHERE release_at IS NOT NULL GROUP BY owner_user_id,browse_type,release_at
  UNION ALL
  SELECT owner_user_id,'*',release_at,COUNT(*) FROM collections_release_projection
  WHERE release_at IS NOT NULL GROUP BY owner_user_id,release_at
 ) entered GROUP BY owner_user_id,browse_type,release_at`

func restoreCollectionReleaseProjection(ctx context.Context, tx *sql.Tx) error {
	if err := rebuildCollectionReleaseProjection(ctx, tx); err != nil {
		return err
	}
	// The rebuild used the restored memberships and release dates directly.
	// Any queue entries belong to the target and are now superseded.
	if _, err := tx.ExecContext(ctx, "DELETE FROM collections_release_spec_pending"); err != nil {
		return err
	}
	if store.RestoreDialect(ctx) == store.Postgres {
		if _, err := tx.ExecContext(ctx, "DELETE FROM collections_release_pending"); err != nil {
			return err
		}
	}
	return rebuildCollectionScope(ctx, tx)
}

// rebuildCollectionReleaseProjection is shared with logical restore and the
// SQLite tier swap, which replaces the catalogue without row-level deletes.
// It writes the projection and its totals set-wise with the projection's
// delta triggers off: each of those shifts every later breakpoint, so
// inserting the projection row by row through them took time quadratic in
// the number of collections.
func rebuildCollectionReleaseProjection(ctx context.Context, tx *sql.Tx) error {
	tables := []string{"collections_release_projection", "collections_release_totals"}
	statements := []string{
		"DELETE FROM collections_release_projection",
		"DELETE FROM collections_release_totals",
		"INSERT INTO collections_release_projection SELECT id,owner_user_id,browse_type,release_at FROM collections_release_source",
		collectionReleaseTotalsSQL,
	}
	if store.RestoreDialect(ctx) == store.Postgres {
		return store.RebuildPostgresRestoreTables(ctx, tx, tables, statements...)
	}
	return withoutSQLiteTriggers(ctx, tx, tables, func() error {
		for _, q := range statements {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
}

// withoutSQLiteTriggers runs fn with the triggers on tables dropped, then
// creates them again in their original order inside the same transaction.
func withoutSQLiteTriggers(ctx context.Context, tx *sql.Tx, tables []string, fn func() error) error {
	rows, err := tx.QueryContext(ctx, `SELECT name, sql FROM sqlite_master WHERE type='trigger' AND sql IS NOT NULL AND tbl_name IN (`+
		store.Placeholders(len(tables))+`) ORDER BY rowid`, anySlice(tables)...)
	if err != nil {
		return err
	}
	var names, defs []string
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			rows.Close()
			return err
		}
		names, defs = append(names, name), append(defs, def)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range names {
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER "`+strings.ReplaceAll(name, `"`, `""`)+`"`); err != nil {
			return err
		}
	}
	if err := fn(); err != nil {
		return err
	}
	for _, def := range defs {
		if _, err := tx.ExecContext(ctx, def); err != nil {
			return err
		}
	}
	return nil
}

func anySlice(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

func rebuildCollectionReleaseAfterTierSwap(ctx context.Context, tx *sql.Tx) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='collections_release_projection')").Scan(&exists); err != nil || !exists {
		return err
	}
	if err := rebuildCollectionReleaseProjection(ctx, tx); err != nil {
		return err
	}
	return rebuildCollectionScope(ctx, tx)
}
