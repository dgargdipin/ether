package catalog

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"github.com/braedonsaunders/ether/internal/store"
)

// A library's date fallback admits a series only once it has aired
// (showGateSQL with GateShowAired). For a series released before the gate's
// premiere window, that is true from the earliest of its airing facts on:
// its stored last air date, the release of a regular season or episode, or
// always, for a manual series and a synced series without a regular child
// row to judge (settledShowSummarySQL, airedShowEpisodesSQL).
//
// catalog_show_aired keeps that instant, aired_at, for every series, NULL
// when none of the facts holds. It is maintained on the writes of the series
// row and of its seasons and episodes, so a count that needs "has aired" can
// read an index range of the series that air in the coming hour or later,
// instead of judging every series.
//
// The writes only queue the series key: catalog_titles is the hottest table,
// and a trigger that does the work inside each title statement compiles into
// every title write (store.SQLiteCommitWork). On SQLite the queued series are
// recomputed once before the write commits; on PostgreSQL a deferred trigger
// does it once per transaction, with a plan made when it runs.
const (
	showAiredComponent = "catalog_show_aired"
	showAiredVersion   = 1
	// showAiredAlways is aired_at for a series that passes the gate
	// whatever the time.
	showAiredAlways int64 = -1 << 62
)

var showAiredAlwaysSQL = strconv.FormatInt(showAiredAlways, 10)

var showAiredSchema = `
CREATE TABLE catalog_show_aired(key BIGINT PRIMARY KEY, aired_at BIGINT);
CREATE INDEX catalog_show_aired_at ON catalog_show_aired(aired_at,key) WHERE aired_at IS NOT NULL;
CREATE INDEX catalog_show_aired_never ON catalog_show_aired(key) WHERE aired_at IS NULL;
CREATE VIEW catalog_show_aired_source AS
 SELECT t.key, CASE WHEN t.manual_type<>'' THEN ` + showAiredAlwaysSQL + ` ELSE COALESCE((SELECT MIN(v) FROM (
  SELECT NULLIF(t.last_air_ts,0) AS v
  UNION ALL SELECT MIN(e.released_ts) FROM catalog_titles e
   WHERE e.show_key=t.key AND e.type='episode' AND e.adult=0 AND e.season>0 AND e.release_known=1
  UNION ALL SELECT MIN(s.released_ts) FROM catalog_titles s
   WHERE s.show_key=t.key AND s.type='season' AND s.adult=0 AND s.season>0 AND s.release_known=1) facts),
  CASE WHEN t.leaf_count>0 AND t.last_air_ts=0 AND NOT EXISTS (SELECT 1 FROM catalog_titles c
   WHERE c.show_key=t.key AND c.season>0 AND c.type IN ('season','episode')) THEN ` + showAiredAlwaysSQL + ` END) END AS aired_at
 FROM catalog_titles t WHERE t.type='show';
`

// showAiredColumns are the title columns aired_at reads, of the series and
// of its children.
const showAiredColumns = "key,type,show_key,season,adult,release_known,released_ts,manual_type,leaf_count,last_air_ts"

func showAiredChanged(old, new, distinct string) string {
	out := ""
	for i, column := range []string{"key", "type", "show_key", "season", "adult", "release_known", "released_ts", "manual_type", "leaf_count", "last_air_ts"} {
		if i > 0 {
			out += " OR "
		}
		out += old + "." + column + " " + distinct + " " + new + "." + column
	}
	return out
}

// showAiredParent is the series a title row's aired_at depends on.
func showAiredParent(row string) string {
	return "CASE WHEN " + row + ".type='show' THEN " + row + ".key ELSE " + row + ".show_key END"
}

const showAiredTypes = "('show','season','episode')"

func sqliteShowAiredQueue(row string) string {
	return `INSERT INTO catalog_show_aired_pending(key) SELECT ` + showAiredParent(row) + ` WHERE ` + row + `.type IN ` + showAiredTypes + `
 ON CONFLICT(key) DO UPDATE SET key=excluded.key;`
}

var sqliteShowAiredTriggers = `
CREATE TABLE catalog_show_aired_pending(key INTEGER PRIMARY KEY);
CREATE TRIGGER catalog_show_aired_title_insert AFTER INSERT ON catalog_titles WHEN new.type IN ` + showAiredTypes + `
 BEGIN ` + sqliteShowAiredQueue("new") + ` END;
CREATE TRIGGER catalog_show_aired_title_delete AFTER DELETE ON catalog_titles WHEN old.type IN ` + showAiredTypes + `
 BEGIN ` + sqliteShowAiredQueue("old") + ` END;
CREATE TRIGGER catalog_show_aired_title_update AFTER UPDATE OF ` + showAiredColumns + ` ON catalog_titles
 WHEN (old.type IN ` + showAiredTypes + ` OR new.type IN ` + showAiredTypes + `) AND (` + showAiredChanged("old", "new", "IS NOT") + `)
 BEGIN ` + sqliteShowAiredQueue("old") + sqliteShowAiredQueue("new") + ` END;
`

// showAiredLockNamespace keys the PostgreSQL advisory locks that order two
// transactions recomputing the same series.
const showAiredLockNamespace = 1936221540

var postgresShowAiredTriggers = `
CREATE TABLE catalog_show_aired_pending(key BIGINT NOT NULL);
CREATE TABLE catalog_show_aired_fold(xid BIGINT PRIMARY KEY);
CREATE FUNCTION catalog_show_aired_queue() RETURNS void LANGUAGE sql AS $$
 INSERT INTO catalog_show_aired_fold(xid) VALUES (txid_current()) ON CONFLICT (xid) DO NOTHING
$$;
CREATE FUNCTION catalog_show_aired_added() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 INSERT INTO catalog_show_aired_pending(key)
 SELECT DISTINCT ` + showAiredParent("a") + ` FROM ether_show_aired_added a WHERE a.type IN ` + showAiredTypes + `;
 IF FOUND THEN PERFORM catalog_show_aired_queue(); END IF;
 RETURN NULL;
END $$;
CREATE FUNCTION catalog_show_aired_removed() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 INSERT INTO catalog_show_aired_pending(key)
 SELECT DISTINCT ` + showAiredParent("r") + ` FROM ether_show_aired_removed r WHERE r.type IN ` + showAiredTypes + `;
 IF FOUND THEN PERFORM catalog_show_aired_queue(); END IF;
 RETURN NULL;
END $$;
CREATE FUNCTION catalog_show_aired_change() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 IF OLD.type IN ` + showAiredTypes + ` THEN
  INSERT INTO catalog_show_aired_pending(key) VALUES (` + showAiredParent("OLD") + `);
 END IF;
 IF NEW.type IN ` + showAiredTypes + ` AND (NOT OLD.type IN ` + showAiredTypes + ` OR ` + showAiredParent("OLD") + `<>` + showAiredParent("NEW") + `) THEN
  INSERT INTO catalog_show_aired_pending(key) VALUES (` + showAiredParent("NEW") + `);
 END IF;
 PERFORM catalog_show_aired_queue();
 RETURN NULL;
END $$;
CREATE FUNCTION catalog_show_aired_fold() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE shows BIGINT[];
BEGIN
 DELETE FROM catalog_show_aired_fold WHERE xid=NEW.xid;
 EXECUTE $q$WITH q AS (DELETE FROM catalog_show_aired_pending RETURNING key)
  SELECT array_agg(DISTINCT key ORDER BY key) FROM q$q$ INTO shows;
 IF shows IS NULL THEN RETURN NULL; END IF;
 PERFORM catalog_show_aired_refresh(shows);
 RETURN NULL;
END $$;
` + postgresShowAiredRefresh + `
CREATE TRIGGER catalog_show_aired_change AFTER UPDATE OF ` + showAiredColumns + ` ON catalog_titles
 FOR EACH ROW WHEN ((OLD.type IN ` + showAiredTypes + ` OR NEW.type IN ` + showAiredTypes + `) AND (` + showAiredChanged("OLD", "NEW", "IS DISTINCT FROM") + `))
 EXECUTE FUNCTION catalog_show_aired_change();
CREATE TRIGGER catalog_show_aired_insert AFTER INSERT ON catalog_titles
 REFERENCING NEW TABLE AS ether_show_aired_added FOR EACH STATEMENT EXECUTE FUNCTION catalog_show_aired_added();
CREATE TRIGGER catalog_show_aired_delete AFTER DELETE ON catalog_titles
 REFERENCING OLD TABLE AS ether_show_aired_removed FOR EACH STATEMENT EXECUTE FUNCTION catalog_show_aired_removed();
CREATE CONSTRAINT TRIGGER catalog_show_aired_fold AFTER INSERT ON catalog_show_aired_fold
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION catalog_show_aired_fold();
`

// catalog_show_aired_refresh recomputes the given series. A collection's
// scope row follows aired_at (collections_scope_projection), and the
// collections' triggers take the release lock before any series lock, so a
// refresh of a collection member takes it first too. Each series is then
// locked in key order: a refresh that waited reads what the other
// transaction committed. The statements are planned when they run.
var postgresShowAiredRefresh = `CREATE FUNCTION catalog_show_aired_refresh(shows BIGINT[]) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
 IF to_regclass('collections_release_lock') IS NOT NULL THEN
  EXECUTE $q$SELECT count(*) FROM (SELECT 1 FROM collections_release_lock WHERE id=1
   AND EXISTS(SELECT 1 FROM collections_members WHERE key=ANY($1)) FOR UPDATE) l$q$ USING shows;
 END IF;
 EXECUTE $q$SELECT count(*) FROM (SELECT pg_advisory_xact_lock(` + strconv.Itoa(showAiredLockNamespace) + `, CAST(k % 2147483647 AS INTEGER))
  FROM (SELECT k FROM unnest($1) k ORDER BY k) o) l$q$ USING shows;
 EXECUTE $q$INSERT INTO catalog_show_aired(key,aired_at) SELECT key,aired_at FROM catalog_show_aired_source WHERE key=ANY($1)
  ON CONFLICT(key) DO UPDATE SET aired_at=excluded.aired_at
  WHERE catalog_show_aired.aired_at IS DISTINCT FROM excluded.aired_at$q$ USING shows;
 EXECUTE $q$DELETE FROM catalog_show_aired a WHERE a.key=ANY($1)
  AND NOT EXISTS(SELECT 1 FROM catalog_titles t WHERE t.key=a.key AND t.type='show')$q$ USING shows;
END $$;
`

func init() {
	store.RegisterAfter(showAiredComponent, "catalog", "catalog_episode_parent_order")
	store.Register(showAiredComponent, showAiredVersion, "")
	chunk := func(pg bool) func(context.Context, *sql.Tx, string) (string, bool, error) {
		return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
			if cursor == "" {
				ddl := showAiredSchema + sqliteShowAiredTriggers
				if pg {
					ddl = showAiredSchema + postgresShowAiredTriggers
				}
				_, err := tx.ExecContext(ctx, ddl)
				return strconv.FormatInt(showKeyStart, 10), false, err
			}
			return showAiredBackfill(ctx, tx, cursor, pg)
		}
	}
	store.RegisterSQLiteChunks(showAiredComponent, showAiredVersion, chunk(false))
	store.RegisterPostgresChunks(showAiredComponent, showAiredVersion, chunk(true))
	for _, table := range []string{"catalog_show_aired", "catalog_show_aired_pending", "catalog_show_aired_fold"} {
		store.RegisterLocalTable(table)
	}
	store.RegisterRestore(showAiredComponent, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return rebuildShowAired, nil
	}, "catalog_show_aired", "catalog_show_aired_pending", "catalog_show_aired_fold")
	store.RegisterSQLiteCommitWork(store.SQLiteCommitWork{
		Name:    "series airing",
		Setup:   installSQLiteShowAiredSession,
		Tables:  []string{"catalog_titles"},
		Pending: `SELECT EXISTS(SELECT 1 FROM temp.catalog_show_aired_queued)`,
		Run:     drainSQLiteShowAired,
		Orphans: `SELECT EXISTS(SELECT 1 FROM main.catalog_show_aired_pending)`,
		Repair:  repairSQLiteShowAiredBatch,
	})
}

// showAiredBackfill fills one page of series. The triggers keep every row
// they touch exact from the first chunk on.
func showAiredBackfill(ctx context.Context, tx *sql.Tx, cursor string, pg bool) (string, bool, error) {
	const page = 256
	after, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil {
		return cursor, false, err
	}
	var last int64
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(key),0),COUNT(*) FROM (
		SELECT key FROM catalog_titles WHERE key>? AND key<? AND type='show' ORDER BY key LIMIT ?) page_keys`, after, showKeyEnd, page).Scan(&last, &n); err != nil {
		return cursor, false, err
	}
	if n == 0 {
		return cursor, true, nil
	}
	if pg {
		_, err = tx.ExecContext(ctx, `SELECT catalog_show_aired_refresh(ARRAY(SELECT key FROM catalog_titles WHERE key>? AND key<=? AND type='show' ORDER BY key))`, after, last)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO catalog_show_aired(key,aired_at) SELECT key,aired_at FROM catalog_show_aired_source WHERE key>? AND key<=?
			ON CONFLICT(key) DO UPDATE SET aired_at=excluded.aired_at WHERE catalog_show_aired.aired_at IS NOT excluded.aired_at`, after, last)
	}
	if err != nil {
		return cursor, false, err
	}
	return strconv.FormatInt(last, 10), n < page, nil
}

// showAiredInstalled reports whether the migration created the table.
func showAiredInstalled(ctx context.Context, tx *sql.Tx, d store.Dialect) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='catalog_show_aired')`
	if d == store.Postgres {
		query = `SELECT to_regclass('catalog_show_aired') IS NOT NULL`
	}
	var installed bool
	err := tx.QueryRowContext(ctx, query).Scan(&installed)
	return installed, err
}

func rebuildShowAired(ctx context.Context, tx *sql.Tx) error {
	for _, q := range []string{
		"DELETE FROM catalog_show_aired_pending",
		// Only the rows that change are written: the aired stage
		// (tally_unaired.go) restages each series whose row changes.
		"DELETE FROM catalog_show_aired WHERE NOT EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=catalog_show_aired.key AND t.type='show')",
		`INSERT INTO catalog_show_aired(key,aired_at) SELECT key,aired_at FROM catalog_show_aired_source WHERE true
 ON CONFLICT(key) DO UPDATE SET aired_at=excluded.aired_at WHERE catalog_show_aired.aired_at IS DISTINCT FROM excluded.aired_at`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// sqliteShowAiredSession gives a connection its own copy of the series its
// writes queue, as sqliteRatingQueueSession does.
const sqliteShowAiredSession = `
CREATE TEMP TABLE IF NOT EXISTS catalog_show_aired_queued (key INTEGER PRIMARY KEY);
CREATE TEMP TRIGGER IF NOT EXISTS catalog_show_aired_pending_insert AFTER INSERT ON main.catalog_show_aired_pending BEGIN
 INSERT INTO catalog_show_aired_queued(key) VALUES(NEW.key) ON CONFLICT DO NOTHING;
END;
CREATE TEMP TRIGGER IF NOT EXISTS catalog_show_aired_pending_update AFTER UPDATE ON main.catalog_show_aired_pending BEGIN
 INSERT INTO catalog_show_aired_queued(key) VALUES(NEW.key) ON CONFLICT DO NOTHING;
END;
`

func installSQLiteShowAiredSession(ctx context.Context, session store.SQLiteSession) (bool, error) {
	ready, err := session.QueryBoolContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name='catalog_show_aired_pending')`)
	if err != nil || !ready {
		return ready, err
	}
	err = session.ExecContext(ctx, sqliteShowAiredSession)
	return err == nil, err
}

// The statements of one drain, over the series queued on this connection.
const (
	sqliteShowAiredRefresh = `INSERT INTO catalog_show_aired(key,aired_at)
 SELECT key,aired_at FROM catalog_show_aired_source WHERE key IN (SELECT key FROM temp.catalog_show_aired_queued)
 ON CONFLICT(key) DO UPDATE SET aired_at=excluded.aired_at WHERE catalog_show_aired.aired_at IS NOT excluded.aired_at`
	sqliteShowAiredGone = `DELETE FROM catalog_show_aired WHERE key IN (SELECT key FROM temp.catalog_show_aired_queued)
 AND NOT EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=catalog_show_aired.key AND t.type='show')`
	sqliteShowAiredDone   = `DELETE FROM main.catalog_show_aired_pending WHERE key IN (SELECT key FROM temp.catalog_show_aired_queued)`
	sqliteShowAiredQueued = `DELETE FROM temp.catalog_show_aired_queued`
	sqliteShowAiredTake   = `INSERT INTO temp.catalog_show_aired_queued(key) SELECT key FROM main.catalog_show_aired_pending ORDER BY key LIMIT ? ON CONFLICT DO NOTHING`
)

func drainSQLiteShowAired(ctx context.Context, conn store.SQLiteWorkConn) error {
	for _, statement := range []string{sqliteShowAiredRefresh, sqliteShowAiredGone, sqliteShowAiredDone, sqliteShowAiredQueued} {
		if _, err := conn.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// repairSQLiteShowAiredBatch recomputes series that another program, or a
// connection opened before the queue existed, left queued.
func repairSQLiteShowAiredBatch(ctx context.Context, tx *sql.Tx) (bool, error) {
	var ready bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM temp.sqlite_schema WHERE type='table' AND name='catalog_show_aired_queued')`).Scan(&ready); err != nil {
		return false, err
	}
	if !ready {
		return false, errors.New("catalog: series airing queue is not installed on this SQLite connection")
	}
	result, err := tx.ExecContext(ctx, sqliteShowAiredTake, storedLexiconBatch)
	if err != nil {
		return false, err
	}
	taken, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return taken < storedLexiconBatch, drainSQLiteShowAired(ctx, sqliteTxWork{tx})
}
