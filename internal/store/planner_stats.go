package store

import (
	"context"
	"database/sql"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"
	"weak"
)

// Planner statistics.
//
// SQLite plans from sqlite_stat1. PRAGMA optimize keeps it current, but with
// its default mask it runs ANALYZE under a temporary analysis_limit of 2000
// rows per index, cut to as few as 100 when it checks many tables. A sampled
// ANALYZE reads only the start of each index, so a low-cardinality leading
// column looks almost unique. On a 540k-title catalogue every type-leading
// index of catalog_titles came out at 312 rows per type instead of 135,000.
// The planner then walked every episode through a type-leading index for
// per-show reads (Swiftfin recently added took 1.75 s instead of 52 ms, and
// series pages 12 s). The rank tables, genre pairs, credits and person names
// sample just as badly.
//
// Ether therefore never lets SQLite sample. Without that limit (mask
// 0x10002) optimize reads every row, but analyses every stale table in one
// write transaction. RefreshStatistics asks PRAGMA optimize, in its
// debugging mode, which tables are stale and analyses them itself, from
// every row, one index per statement.

func init() {
	// Servers upgraded from earlier releases carry sampled statistics:
	// from PRAGMA optimize in daily maintenance, and from the old title-tier
	// cleanup's analysis_limit=1000 (1001 rows per type on a 190k-title lab
	// catalogue). Their row counts still match, so optimize never calls
	// them stale. Replace them once with complete statistics.
	Register("planner_statistics", 1, `PRAGMA analysis_limit=0; ANALYZE;`)
	RegisterDialect("planner_statistics", 1, Postgres, `SELECT 1;`)
}

// RefreshStatistics gives complete planner statistics to every table whose
// statistics are stale, in SQLite's own terms: an index without statistics,
// or a row count ten times larger or smaller than they record. It returns
// the tables it analysed. A large table is analysed in a scratch copy and
// its statistics installed in one short write (planner_stats_copy.go); a
// small one in place, one index per statement. Every pooled connection
// plans with the new statistics from its next statement.
//
// PostgreSQL's autovacuum analyses tables itself (and Maintain runs ANALYZE);
// there it does nothing.
func RefreshStatistics(ctx context.Context, db *sql.DB) ([]string, error) {
	return refreshStatistics(ctx, db, false)
}

func refreshStatistics(ctx context.Context, db *sql.DB, startup bool) ([]string, error) {
	if DialectOf(db) == Postgres {
		return nil, nil
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stale, err := staleTables(ctx, conn)
	if err != nil || len(stale) == 0 {
		return nil, err
	}
	if startup {
		stale, err = missingStatistics(ctx, conn, stale)
		if err != nil || len(stale) == 0 {
			return nil, err
		}
	}
	started := time.Now()
	var analysed []string
	var ran int
	var longest time.Duration
	analyze := analyzeTable
	if startup {
		// There are no live requests at startup. Scan the existing indexes
		// instead of copying every row and rebuilding the indexes first.
		analyze = analyzeFull
		WorkProgress(ctx, "optimizing", 0, len(stale))
	}
	err = withFullAnalysis(ctx, conn, func() error {
		for _, t := range stale {
			took, n, err := analyze(ctx, conn, t)
			ran += n
			if err != nil {
				return err
			}
			longest = max(longest, took)
			analysed = append(analysed, t)
			if startup {
				WorkProgress(ctx, "optimizing", len(analysed), len(stale))
			}
		}
		return nil
	})
	if ran > 0 {
		if rerr := reloadStatistics(ctx, conn); err == nil {
			err = rerr
		}
	}
	if len(analysed) > 0 {
		storeLog().Info("store: planner statistics refreshed", "tables", strings.Join(analysed, ","),
			"took", time.Since(started).Round(time.Millisecond), "longest_statement", longest.Round(time.Millisecond))
	}
	return analysed, err
}

// AnalyzeFull gives the named tables or indexes complete planner statistics,
// a table one index per statement, and has every pooled connection plan
// with them. Use it after a bulk change whose statistics must not wait for
// maintenance: a rebuilt index has none at all.
func AnalyzeFull(ctx context.Context, db *sql.DB, names ...string) error {
	if DialectOf(db) == Postgres || len(names) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var ran int
	err = withFullAnalysis(ctx, conn, func() error {
		for _, n := range names {
			_, count, err := analyzeTable(ctx, conn, n)
			ran += count
			if err != nil {
				return err
			}
		}
		return nil
	})
	if ran > 0 {
		if rerr := reloadStatistics(ctx, conn); err == nil {
			err = rerr
		}
	}
	return err
}

// maintenanceHold bounds how long other in-process writers queue behind
// one analysed index build or ANALYZE. release clears it the moment the
// build commits, so the bound only bites a stuck build; each waiter's own
// context deadline still applies. It is generous because a full index
// build on a million-title catalogue is minutes of legitimate work, and a
// writer that gives up here fails exactly as it did at 10 s before #407.
const maintenanceHold = 10 * time.Minute

var dbGates sync.Map // weak.Pointer[sql.DB] -> *writeGate

// gateOfDB is db's write gate, or nil where writes are ungated
// (PostgreSQL, in-memory). The gate outlives the checkout used to
// find it: gates are process-wide per database file. The result is
// cached per *sql.DB for hot callers (BackgroundWrite).
func gateOfDB(ctx context.Context, db *sql.DB) *writeGate {
	if db == nil {
		return nil
	}
	if _, ok := db.Driver().(*stmtDriver); !ok {
		return nil
	}
	key := weak.Make(db)
	if v, ok := dbGates.Load(key); ok {
		return v.(*writeGate)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil
	}
	gate := connGate(conn)
	_ = conn.Close()
	if _, loaded := dbGates.LoadOrStore(key, gate); !loaded {
		runtime.AddCleanup(db, func(k weak.Pointer[sql.DB]) {
			dbGates.Delete(k)
		}, key)
	}
	return gate
}

// MaintenanceHold marks db as under startup or maintenance work that
// itself writes through the write gate in many steps (schema migration,
// credential sealing, the startup WAL checkpoint). While a hold is
// active, this process's other SQLite writers — background jobs that
// started around it — queue for the work instead of failing at the
// 10-second write-gate wait. Call the returned end func when the work
// finishes. Holds nest. On PostgreSQL and in-memory databases it does
// nothing.
func MaintenanceHold(ctx context.Context, db *sql.DB) (func(), error) {
	gate := gateOfDB(ctx, db)
	gate.beginMaintenance(time.Now().Add(maintenanceHold))
	var once sync.Once
	return func() { once.Do(func() { gate.endMaintenance() }) }, nil
}

// connGate is the write gate of the database conn belongs to. It takes no
// SQLite connection from the pool to find out.
func connGate(conn *sql.Conn) *writeGate {
	var gate *writeGate
	_ = conn.Raw(func(dc any) error {
		if c, ok := dc.(*stmtConn); ok {
			gate = c.fileGate()
		}
		return nil
	})
	return gate
}

// CreateIndexAnalyzed builds an index with create and analyses it from
// every row in the same transaction. Other connections see the index and
// its statistics together, on one schema change. An index committed
// without statistics looks nearly unique to every connection's planner
// (SQLite assumes about ten rows per leading value) for as long as it
// stays that way: a type-leading index then wins "the latest episode of
// this show" over the show's own index and walks every episode, a row
// lookup each. The write lock is held for the build and one scan of the
// new index. On PostgreSQL it runs create alone.
func CreateIndexAnalyzed(ctx context.Context, db *sql.DB, name, create string) error {
	if DialectOf(db) == Postgres {
		_, err := db.ExecContext(ctx, create)
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	gate := connGate(conn)
	return withFullAnalysis(ctx, conn, func() error {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		gate.extendHeld(time.Now().Add(maintenanceHold))
		if _, err := tx.ExecContext(ctx, create); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `ANALYZE `+quoteIdent(name)); err != nil {
			return fmt.Errorf("store: analyze %s: %w", name, err)
		}
		return tx.Commit()
	})
}

// staleTables lists the tables PRAGMA optimize would analyse, checking
// every table (0x10000) rather than only those this connection used. The
// debugging bit (0x01) makes it name them instead of analysing them under
// its sampling limit. Empty tables with no row counts to correct are left
// out: ANALYZE records nothing for an empty table without partial indexes,
// so optimize names it every time.
func staleTables(ctx context.Context, conn *sql.Conn) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `PRAGMA optimize=0x10003`)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			return nil, err
		}
		if name, ok := optimizeTarget(line); ok {
			names = append(names, name)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(names) == 0 {
		return nil, err
	}
	var stat1 int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name='sqlite_stat1'`).Scan(&stat1); err != nil {
		return nil, err
	}
	out := names[:0]
	for _, n := range names {
		var rows, counted int
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+quoteIdent(n)+`)`).Scan(&rows); err != nil {
			return nil, err
		}
		if rows == 0 && stat1 > 0 {
			if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_stat1 WHERE tbl=? AND CAST(stat AS INTEGER) > 0)`, n).Scan(&counted); err != nil {
				return nil, err
			}
		}
		if rows != 0 || counted != 0 {
			out = append(out, n)
		}
	}
	return out, nil
}

// missingStatistics keeps startup analysis limited to indexes with no
// statistics. Existing estimates remain usable until the scheduled refresh.
func missingStatistics(ctx context.Context, conn *sql.Conn, tables []string) ([]string, error) {
	var stat1 int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name='sqlite_stat1'`).Scan(&stat1); err != nil || stat1 == 0 {
		return tables, err
	}
	missing := tables[:0]
	for _, table := range tables {
		var needed bool
		err := conn.QueryRowContext(ctx, `SELECT
			NOT EXISTS (SELECT 1 FROM sqlite_stat1 WHERE tbl=?) OR
			EXISTS (SELECT 1 FROM pragma_index_list(?) i WHERE
				NOT EXISTS (SELECT 1 FROM sqlite_stat1 s WHERE s.tbl=? AND
					(s.idx=i.name OR (i.origin='pk' AND s.idx=s.tbl))))`, table, table, table).Scan(&needed)
		if err != nil {
			return nil, err
		}
		if needed {
			missing = append(missing, table)
		}
	}
	return missing, nil
}

// optimizeTarget parses one line of PRAGMA optimize's debugging output,
// `ANALYZE "main"."table"`, into the table name.
func optimizeTarget(line string) (string, bool) {
	rest, ok := strings.CutPrefix(line, `ANALYZE "main".`)
	if !ok || len(rest) < 2 || rest[0] != '"' || rest[len(rest)-1] != '"' {
		return "", false
	}
	return strings.ReplaceAll(rest[1:len(rest)-1], `""`, `"`), true
}

// withFullAnalysis runs fn with conn's analysis_limit at 0 (every row) and
// restores the previous limit.
func withFullAnalysis(ctx context.Context, conn *sql.Conn, fn func() error) error {
	var limit int
	if err := conn.QueryRowContext(ctx, `PRAGMA analysis_limit`).Scan(&limit); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA analysis_limit=0`); err != nil {
		return err
	}
	err := fn()
	if limit != 0 {
		if _, rerr := conn.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf(`PRAGMA analysis_limit=%d`, limit)); err == nil {
			err = rerr
		}
	}
	return err
}

// analyzeFull analyses one table or index on conn. A table with indexes is
// analysed one index per statement, which records the same statistics as
// ANALYZE of the table but holds the write lock for one index scan at a
// time. It returns the longest statement and the number of ANALYZE statements
// committed.
func analyzeFull(ctx context.Context, conn *sql.Conn, name string) (time.Duration, int, error) {
	targets := []string{name}
	// pragma_index_list, unlike sqlite_schema, also names a WITHOUT ROWID
	// table's primary key. Left out, that key never had statistics, so
	// PRAGMA optimize called every such table stale and each maintenance
	// pass analysed all of them again.
	rows, err := conn.QueryContext(ctx, `SELECT name FROM pragma_index_list(?) WHERE EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?) ORDER BY name`, name, name)
	if err != nil {
		return 0, 0, err
	}
	var idx []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return 0, 0, err
		}
		idx = append(idx, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	if len(idx) > 0 {
		targets = idx
	}
	gate := connGate(conn)
	var longest time.Duration
	var ran int
	for _, t := range targets {
		began := time.Now()
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return longest, ran, err
		}
		gate.extendHeld(time.Now().Add(maintenanceHold))
		if _, err := tx.ExecContext(ctx, `ANALYZE `+quoteIdent(t)); err != nil {
			tx.Rollback()
			return longest, ran, fmt.Errorf("store: analyze %s: %w", t, err)
		}
		if err := tx.Commit(); err != nil {
			return longest, ran, fmt.Errorf("store: analyze %s: %w", t, err)
		}
		ran++
		longest = max(longest, time.Since(began))
	}
	return longest, ran, nil
}

// reloadStatistics makes every connection load the statistics ANALYZE just
// wrote. ANALYZE reloads them only on its own connection; the others keep
// the statistics they read with the schema, for as long as the pool keeps
// them, and plan every new statement with those. A schema change makes each
// one reload the schema, statistics included, before its next statement. An
// empty view created and dropped in one transaction changes nothing else.
func reloadStatistics(ctx context.Context, conn *sql.Conn) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE VIEW store_statistics_reload AS SELECT 1`); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`DROP VIEW store_statistics_reload`); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}
