package catalog

import (
	"context"
	"database/sql"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A filtered library's franchise total (Plex totalSize on a movie section's
// collections) is the number of franchises with two browsable movies and a
// member the library admits. Proving each franchise walked every franchise.
//
// catalog_franchises.known_count keeps how many of a franchise's browsable
// movies have a known release, so it counts the franchise's catalogue tally
// members. Outside the titles the tally re-checks (plainTallyUnsettled), a
// plain library admits exactly the tally members that have released, and
// those are all of them. The total is then the franchise tally, less the
// franchises without a tally member (a partial index), corrected over the
// franchises that hold a re-checked title.
//
// A movie released after the horizon is pending (tally_pending.go) and not
// a tally member. The pending set appends what it changes of a known count
// to catalog_franchise_known_delta, so a franchise's known count is
// known_count plus its unfolded delta rows. The tally fold moves them
// (foldFranchiseKnown), and a read re-checks the franchises they name.
const (
	franchiseKnownComponent      = "catalog_franchise_known"
	franchiseKnownVersion        = 1
	franchiseKnownOrderedVersion = 2
)

func franchiseKnown(alias string) string {
	return "CASE WHEN " + alias + ".release_known=1 THEN 1 ELSE 0 END"
}

func franchiseKnownSQLite() string {
	member := franchiseMember
	nameVal := func(alias string) string {
		return `COALESCE(NULLIF(` + alias + `.collection_name,''), (SELECT name FROM catalog_collections WHERE tmdb_id=` + alias + `.collection_id), '')`
	}
	upsert := func(alias, where string) string {
		return `INSERT INTO catalog_franchises(collection_id,name,member_count,known_count)
 SELECT ` + alias + `.collection_id,` + nameVal(alias) + `,1,` + franchiseKnown(alias) + ` WHERE ` + where + `
 ON CONFLICT(collection_id) DO UPDATE SET
  member_count=catalog_franchises.member_count+1,
  known_count=catalog_franchises.known_count+excluded.known_count,
  name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE catalog_franchises.name END;`
	}
	decrement := func(where string) string {
		return `UPDATE catalog_franchises SET member_count=member_count-1, known_count=known_count-` + franchiseKnown("old") + `
 WHERE collection_id=old.collection_id AND ` + where + `;
 DELETE FROM catalog_franchises WHERE collection_id=old.collection_id AND member_count<=0 AND ` + where + `;`
	}
	const columns = `type, browsable, adult, collection_id, collection_name, released_ts, release_known`
	changed := `(` + member("old") + `) IS NOT (` + member("new") + `) OR old.collection_id IS NOT new.collection_id OR old.collection_name IS NOT new.collection_name OR old.release_known IS NOT new.release_known`
	return `
DROP TRIGGER catalog_franchises_insert;
DROP TRIGGER catalog_franchises_delete;
DROP TRIGGER catalog_franchises_update;
CREATE TRIGGER catalog_franchises_insert AFTER INSERT ON catalog_titles
WHEN ` + member("new") + ` BEGIN ` + upsert("new", "1") + ` END;
CREATE TRIGGER catalog_franchises_delete AFTER DELETE ON catalog_titles
WHEN ` + member("old") + ` BEGIN ` + decrement("1") + ` END;
CREATE TRIGGER catalog_franchises_update AFTER UPDATE OF ` + columns + ` ON catalog_titles
WHEN ` + changed + ` BEGIN
 ` + decrement(member("old")) + `
 ` + upsert("new", member("new")) + `
END;
`
}

func franchiseKnownPostgres() string {
	nameVal := `COALESCE(NULLIF(NEW.collection_name,''), (SELECT name FROM catalog_collections WHERE tmdb_id=NEW.collection_id), '')`
	const columns = `type, browsable, adult, collection_id, collection_name, released_ts, release_known`
	changed := pgDistinct(`(` + franchiseMember("old") + `) IS NOT (` + franchiseMember("new") + `) OR old.collection_id IS NOT new.collection_id OR old.collection_name IS NOT new.collection_name OR old.release_known IS NOT new.release_known`)
	// The row trigger only records contributions. A move between two
	// franchises takes both counter rows in the statement trigger's key
	// order, even when another writer moves in the opposite direction.
	return `
ALTER TABLE catalog_title_counter_changes ADD COLUMN IF NOT EXISTS known_d BIGINT NOT NULL DEFAULT 0;
CREATE OR REPLACE FUNCTION catalog_franchises_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP IN ('UPDATE','DELETE') AND ` + franchiseMember("OLD") + ` THEN
  INSERT INTO catalog_title_counter_changes(xid, collection_id, d, known_d)
  VALUES (txid_current(), OLD.collection_id, -1, -(` + franchiseKnown("OLD") + `));
  PERFORM catalog_title_counter_noted();
 END IF;
 IF TG_OP IN ('INSERT','UPDATE') AND ` + franchiseMember("NEW") + ` THEN
  INSERT INTO catalog_title_counter_changes(xid, collection_id, name, d, known_d)
  VALUES (txid_current(), NEW.collection_id, ` + nameVal + `, 1, ` + franchiseKnown("NEW") + `);
  PERFORM catalog_title_counter_noted();
 END IF;
 RETURN NULL;
END $$;
DROP TRIGGER catalog_franchises_update ON catalog_titles;
CREATE TRIGGER catalog_franchises_update AFTER UPDATE OF ` + columns + ` ON catalog_titles
 FOR EACH ROW WHEN (` + changed + `) EXECUTE FUNCTION catalog_franchises_fn();
CREATE OR REPLACE FUNCTION catalog_title_counters_apply() RETURNS trigger LANGUAGE plpgsql AS $$` + pgTitleCountersApplyStart + `
 INSERT INTO catalog_franchises(collection_id, name, member_count, known_count)
 SELECT collection_id, COALESCE((array_agg(name ORDER BY id DESC) FILTER (WHERE d>0 AND name<>''))[1], ''), SUM(d), SUM(known_d)
 FROM catalog_title_counter_changes WHERE xid=me AND collection_id IS NOT NULL
 GROUP BY collection_id ORDER BY collection_id
 ON CONFLICT(collection_id) DO UPDATE SET member_count=catalog_franchises.member_count+EXCLUDED.member_count,
  known_count=catalog_franchises.known_count+EXCLUDED.known_count,
  name=CASE WHEN EXCLUDED.name<>'' THEN EXCLUDED.name ELSE catalog_franchises.name END
 WHERE EXCLUDED.member_count<>0 OR EXCLUDED.known_count<>0 OR (EXCLUDED.name<>'' AND EXCLUDED.name<>catalog_franchises.name);` + pgTitleCountersApplyFinish + `
DROP TRIGGER catalog_title_counters_apply ON catalog_titles;
CREATE TRIGGER catalog_title_counters_apply AFTER INSERT OR DELETE
 OR UPDATE OF key, ` + columns + ` ON catalog_titles
 FOR EACH STATEMENT EXECUTE FUNCTION catalog_title_counters_apply();
`
}

const franchiseKnownSchema = `
ALTER TABLE catalog_franchises ADD COLUMN known_count BIGINT NOT NULL DEFAULT 0;
CREATE INDEX catalog_franchises_unknown ON catalog_franchises(collection_id) WHERE member_count>=2 AND known_count=0;
`

// franchiseKnownRefresh recounts known_count for the franchises predicate
// selects: their settled known members, less the delta rows not yet folded,
// which count them already.
func franchiseKnownRefresh(predicate string) string {
	return `UPDATE catalog_franchises SET known_count=(SELECT COUNT(*) FROM catalog_titles t
 WHERE t.collection_id=catalog_franchises.collection_id AND ` + franchiseMember("t") + ` AND t.release_known=1 AND ` + tallySettledSQL("t.") + `)
 -COALESCE((SELECT SUM(d) FROM catalog_franchise_known_delta k WHERE k.collection_id=catalog_franchises.collection_id),0)
 WHERE ` + predicate
}

// foldFranchiseKnown moves up to limit franchises' delta rows into their
// known_count in one transaction and reports how many rows it moved. On
// PostgreSQL a franchise row a writer holds is left for the next fold: the
// writer may be waiting for a row this fold holds.
func (c *Catalog) foldFranchiseKnown(ctx context.Context, limit int) (int64, error) {
	if ready, err := store.Applied(ctx, c.db, franchiseKnownComponent, franchiseKnownVersion); err != nil || !ready {
		return 0, err
	}
	db := store.WorkDB(ctx, c.db)
	var pending bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_franchise_known_delta)`).Scan(&pending); err != nil || !pending {
		return 0, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var n int64
	if store.DialectOf(c.db) == store.Postgres {
		// The franchises of the first rows: those whose row this fold
		// can lock, and those without a row (their committed rows sum to
		// zero).
		if err := tx.QueryRowContext(ctx, `WITH candidates AS (
 SELECT DISTINCT collection_id FROM (SELECT collection_id FROM catalog_franchise_known_delta ORDER BY id LIMIT ?) first_rows),
locked AS (SELECT f.collection_id FROM catalog_franchises f WHERE f.collection_id IN (SELECT collection_id FROM candidates)
 ORDER BY f.collection_id FOR UPDATE SKIP LOCKED),
taken AS (SELECT collection_id FROM locked UNION ALL
 SELECT c.collection_id FROM candidates c WHERE NOT EXISTS (SELECT 1 FROM catalog_franchises f WHERE f.collection_id=c.collection_id)),
moved AS (DELETE FROM catalog_franchise_known_delta WHERE collection_id IN (SELECT collection_id FROM taken) RETURNING collection_id,d),
summed AS (UPDATE catalog_franchises f SET known_count=f.known_count+m.d
 FROM (SELECT collection_id,SUM(d) AS d FROM moved GROUP BY collection_id) m WHERE f.collection_id=m.collection_id)
SELECT COUNT(*) FROM moved`, limit).Scan(&n); err != nil {
			return 0, err
		}
	} else {
		var hi int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM (SELECT id FROM catalog_franchise_known_delta ORDER BY id LIMIT ?) p`, limit).Scan(&hi); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_franchises SET known_count=known_count+(SELECT SUM(d) FROM catalog_franchise_known_delta k
 WHERE k.collection_id=catalog_franchises.collection_id AND k.id<=?)
 WHERE collection_id IN (SELECT collection_id FROM catalog_franchise_known_delta WHERE id<=?)`, hi, hi); err != nil {
			return 0, err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM catalog_franchise_known_delta WHERE id<=?`, hi)
		if err != nil {
			return 0, err
		}
		n, _ = res.RowsAffected()
	}
	return n, tx.Commit()
}

func init() {
	// The pending set's delta rows (tally_pending.go) are in the count.
	store.RegisterAfter(franchiseKnownComponent, "catalog", tallyPendingComponent)
	store.RegisterAfterVersion(franchiseKnownComponent, franchiseKnownVersion, counterKeyOrderComponent, 1)
	// A migration ceiling excludes versions individually. Version 2 cannot
	// replace the writer until the counter queue exists, even if version 1
	// was also excluded by that ceiling.
	store.RegisterAfterVersion(franchiseKnownComponent, franchiseKnownOrderedVersion, counterKeyOrderComponent, 1)
	store.Register(franchiseKnownComponent, franchiseKnownVersion, "")
	chunk := func(pg bool) func(context.Context, *sql.Tx, string) (string, bool, error) {
		return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
			if cursor == "" {
				ddl := franchiseKnownSchema + franchiseKnownSQLite()
				if pg {
					ddl = franchiseKnownSchema + franchiseKnownPostgres()
				}
				_, err := tx.ExecContext(ctx, ddl)
				return "0", false, err
			}
			return franchiseKnownBackfill(ctx, tx, cursor, pg)
		}
	}
	store.RegisterSQLiteChunks(franchiseKnownComponent, franchiseKnownVersion, chunk(false))
	store.RegisterPostgresChunks(franchiseKnownComponent, franchiseKnownVersion, chunk(true))
	// Existing databases may already have version 1's direct row writers.
	store.Register(franchiseKnownComponent, franchiseKnownOrderedVersion, "")
	store.RegisterDialect(franchiseKnownComponent, franchiseKnownOrderedVersion, store.Postgres, franchiseKnownPostgres())
}

// franchiseKnownBackfill recounts one page of franchises. The triggers keep
// known_count's changes from the first chunk on; the page sets the value
// they change.
func franchiseKnownBackfill(ctx context.Context, tx *sql.Tx, cursor string, pg bool) (string, bool, error) {
	const page = 256
	after, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil {
		return cursor, false, err
	}
	var last int64
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(collection_id),0),COUNT(*) FROM (
		SELECT collection_id FROM catalog_franchises WHERE collection_id>? ORDER BY collection_id LIMIT ?) page_ids`, after, page).Scan(&last, &n); err != nil {
		return cursor, false, err
	}
	if n == 0 {
		return cursor, true, nil
	}
	if pg {
		// A title write changes the row under its lock. Hold the page's
		// rows first, so the count below reads every write committed
		// before it and every later one adds to the value it sets.
		if _, err := tx.ExecContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM catalog_franchises
			WHERE collection_id>? AND collection_id<=? ORDER BY collection_id FOR UPDATE) l`, after, last); err != nil {
			return cursor, false, err
		}
	}
	if _, err := tx.ExecContext(ctx, franchiseKnownRefresh(`collection_id>? AND collection_id<=?`), after, last); err != nil {
		return cursor, false, err
	}
	return strconv.FormatInt(last, 10), n < page, nil
}

// rebuildFranchiseKnown recounts every franchise after the tally was
// rebuilt from its titles. Before the migration it does nothing.
func rebuildFranchiseKnown(ctx context.Context, db execer, pg bool) error {
	var query string
	if pg {
		query = `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='catalog_franchises' AND column_name='known_count')`
	} else {
		query = `SELECT EXISTS(SELECT 1 FROM pragma_table_info('catalog_franchises') WHERE name='known_count')`
	}
	q, ok := db.(interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	if !ok {
		return nil
	}
	var exists bool
	if err := q.QueryRowContext(ctx, query).Scan(&exists); err != nil || !exists {
		return err
	}
	// A restore or fixture rebuild owns the whole projection. Read the
	// members once, rather than asking the planner to run two correlated
	// subqueries for every franchise in the bulk rebuild.
	_, err := db.ExecContext(ctx, `WITH members AS MATERIALIZED (
 SELECT t.collection_id,COUNT(*) AS n FROM catalog_titles t
 WHERE `+franchiseMember("t")+` AND t.release_known=1 AND `+tallySettledSQL("t.")+` GROUP BY t.collection_id
), deltas AS MATERIALIZED (
 SELECT collection_id,SUM(d) AS n FROM catalog_franchise_known_delta GROUP BY collection_id
)
UPDATE catalog_franchises AS target SET known_count=COALESCE(m.n,0)-COALESCE(d.n,0)
FROM catalog_franchises f
LEFT JOIN members m ON m.collection_id=f.collection_id
LEFT JOIN deltas d ON d.collection_id=f.collection_id
WHERE target.collection_id=f.collection_id`)
	return err
}

// franchiseFilteredTotal answers FranchiseFilteredPage's exact total from
// the tally when f is a plain library scope. memberWhere and args are
// franchiseMemberWhere(f).
func (c *Catalog) franchiseFilteredTotal(ctx context.Context, f core.Filter, memberWhere string, args []any) (int, bool, error) {
	if ready, err := store.Applied(ctx, c.db, franchiseKnownComponent, franchiseKnownVersion); err != nil || !ready {
		return 0, false, err
	}
	shapeFilter := f
	shapeFilter.Type, shapeFilter.LocalOnly = core.TypeMovie, true
	unsettled, unsettledArgs, ok := c.plainTallyUnsettled(ctx, shapeFilter, shapeFilter, core.TypeMovie)
	if !ok || f.MaxContentRating != "" {
		return 0, false, nil
	}
	total, err := c.FranchiseTotal(ctx)
	if err != nil {
		return 0, false, err
	}
	// The franchises holding a re-checked title, found from those titles:
	// each is looked up by key, never by scanning the franchise members.
	// PostgreSQL would otherwise hash both sides, so the lookups are
	// fenced LATERAL subqueries there.
	// The franchises with unfolded delta rows are re-checked too: their
	// stored known_count is not their count yet.
	touched := `(SELECT x.collection_id FROM (` + unsettled + `) u
		CROSS JOIN catalog_titles x ON x.key=u.key WHERE x.collection_id>0
		UNION SELECT collection_id FROM catalog_franchise_known_delta) c
		CROSS JOIN catalog_franchises f ON f.collection_id=c.collection_id WHERE f.member_count>=2`
	if store.DialectOf(c.db) == store.Postgres {
		// Only the collection IDs matter here, even when their events sum
		// to zero. Seek past each ID's entire run in the existing index
		// instead of reading and deduplicating every queued event.
		touched = `(WITH RECURSIVE delta_collections(collection_id) AS (
			(SELECT collection_id FROM catalog_franchise_known_delta ORDER BY collection_id LIMIT 1)
			UNION ALL
			SELECT next_delta.collection_id FROM delta_collections prev
			CROSS JOIN LATERAL (SELECT d.collection_id FROM catalog_franchise_known_delta d
				WHERE d.collection_id>prev.collection_id ORDER BY d.collection_id LIMIT 1) next_delta
		)
		SELECT x.collection_id FROM (` + unsettled + `) u
		CROSS JOIN LATERAL (SELECT t.collection_id FROM catalog_titles t WHERE t.key=u.key AND t.collection_id>0 OFFSET 0) x
		UNION SELECT collection_id FROM delta_collections) c
		CROSS JOIN LATERAL (SELECT f.collection_id,f.known_count FROM catalog_franchises f
			WHERE f.collection_id=c.collection_id AND f.member_count>=2 OFFSET 0) f`
	}
	var correction int
	query := `SELECT (SELECT COUNT(*) FROM catalog_franchises` + c.indexedBy("catalog_franchises_unknown") + ` WHERE member_count>=2 AND known_count=0)
	- COALESCE((SELECT SUM(CASE WHEN EXISTS (SELECT 1 FROM catalog_titles t` + c.indexedBy("catalog_franchise_member_order") + `
			WHERE t.collection_id>0 AND t.collection_id=f.collection_id AND (` + memberWhere + `) LIMIT 1 OFFSET 0) THEN 1 ELSE 0 END
		- CASE WHEN f.known_count>0 THEN 1 ELSE 0 END)
		FROM ` + touched + `),0)`
	all := append(append([]any(nil), args...), unsettledArgs...)
	if err := store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), query, all, &correction); err != nil {
		return 0, false, err
	}
	return total - correction, true, nil
}
