package app

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

// The sweep's SQLite estimate must size each loop from what its plan reads.
// A name the statement uses for both a subquery and a table, or a range read
// behind an equality, must not count a whole table, and every real full scan
// or growing sort input must still count.
func TestRouteSweepSQLiteEstimate(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "plan.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`CREATE TABLE items(item_ref TEXT PRIMARY KEY, released INT, level INT)`,
		`CREATE TABLE posting(library_id INT, cell INT, released INT, item_ref TEXT)`,
		`CREATE INDEX posting_released ON posting(library_id, cell, released, item_ref)`,
		`CREATE TABLE watch(user_id INT, rating_key INT, v INT, PRIMARY KEY(user_id, rating_key))`,
		`CREATE TABLE tally(facet TEXT, value TEXT, n INT)`,
		`CREATE INDEX tally_value ON tally(facet, value)`,
		`CREATE TABLE studios(key INT, studio TEXT)`,
		`CREATE INDEX studios_studio ON studios(studio, key)`,
		`CREATE TABLE files(id INTEGER PRIMARY KEY, imdb TEXT, size INT)`,
		`CREATE INDEX files_imdb ON files(imdb) WHERE imdb <> ''`,
		`CREATE TABLE titles(id INTEGER PRIMARY KEY, collection_id INT, v INT)`,
		`CREATE TABLE grams(gram TEXT, item_ref TEXT, v INT, PRIMARY KEY(gram, item_ref)) WITHOUT ROWID`,
		`CREATE INDEX titles_collection ON titles(collection_id)`,
		// 30 items and postings; one viewer has 7 watch rows, the others 3.
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<30)
		 INSERT INTO items SELECT 'i'||i, i, 1 FROM n`,
		`INSERT INTO posting SELECT 1, 1, released, item_ref FROM items`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<7)
		 INSERT INTO watch SELECT 1, i, i FROM n UNION ALL SELECT 2, i, i FROM n WHERE i<=3 UNION ALL SELECT 3, i, i FROM n WHERE i<=3`,
		`INSERT INTO tally SELECT 'studio', 's'||released, 1 FROM items`,
		`INSERT INTO studios SELECT released, 's'||released FROM items`,
		// 20 files have no IMDb ID, which the partial index leaves out.
		`INSERT INTO files(imdb, size) SELECT CASE WHEN released<=3 THEN 'tt1' WHEN released<=5 THEN 'tt2' ELSE '' END, released FROM items WHERE released<=25`,
		// 20 titles are in no collection (0), 4 in collection 5, 2 in 6
		// and 4 have no value at all.
		`INSERT INTO titles(collection_id, v) SELECT CASE WHEN released<=20 THEN 0 WHEN released<=24 THEN 5 WHEN released<=26 THEN 6 END, released FROM items`,
		// Gram 'a' lists every item, 'b' a third of them.
		`INSERT INTO grams SELECT 'a', item_ref, released FROM items UNION ALL SELECT 'b', item_ref, released FROM items WHERE released%3=0`,
		`ANALYZE`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	arm := func(op string) string {
		return `SELECT ? AS shelf, i.item_ref FROM (SELECT i.item_ref, i.released FROM posting a
			INDEXED BY posting_released CROSS JOIN items i ON i.item_ref=a.item_ref
			WHERE a.library_id=? AND a.cell=? AND a.released` + op + `? ORDER BY a.released DESC LIMIT ?) i`
	}
	for _, tc := range []struct {
		name       string
		query      string
		scan, sort int64
	}{{
		// F1: each LIMITed arm is a co-routine named i whose inner join also
		// aliases items as i. The outer sort reads only the co-routines.
		name:  "subquery alias shared with its table",
		query: arm(">") + ` UNION ALL ` + arm("<") + ` ORDER BY 1, 2`,
	}, {
		// F10: a UNION ALL tally co-routine shares its alias with a table.
		name: "union co-routine alias shared with a table",
		query: `SELECT s.key FROM studios s WHERE s.studio=? AND (SELECT SUM(n) FROM
			(SELECT n FROM tally WHERE facet=? AND value=? UNION ALL SELECT n FROM tally WHERE facet=? AND value=?) s) > ?`,
	}, {
		// F9: a range behind an equality reads one viewer's rows.
		name:  "range after an equality",
		query: `SELECT w.rating_key FROM watch w WHERE w.user_id=? AND w.rating_key>? AND w.rating_key<? ORDER BY w.v`,
		sort:  7,
	}, {
		// F3: an equality on a non-unique index reads one key's rows, and a
		// sort over them grows with that key's rows.
		name:  "sort over an equality read",
		query: `SELECT w.rating_key FROM watch w WHERE w.user_id=? ORDER BY w.v`,
		sort:  7,
	}, {
		// A partial index holds no row its WHERE clause leaves out, so the
		// rows it excludes never size a read through it.
		name:  "sort over an equality read on a partial index",
		query: `SELECT id FROM files INDEXED BY files_imdb WHERE imdb <> '' AND imdb=? ORDER BY size`,
		sort:  3,
	}, {
		name:  "partial index walk into a sort",
		query: `SELECT id FROM files INDEXED BY files_imdb WHERE imdb <> '' ORDER BY size`,
		sort:  5,
	}, {
		// No lookup by ID asks for "none" or matches NULL through a
		// parameter, so those groups never size it.
		name:  "sort over an equality read past the none value",
		query: `SELECT t.id FROM titles t WHERE t.collection_id=? ORDER BY t.v`,
		sort:  4,
	}, {
		name:  "join-driven equality read past the none value",
		query: `SELECT t.id FROM items i CROSS JOIN titles t INDEXED BY titles_collection ON t.collection_id=i.released ORDER BY t.v`,
		scan:  30, sort: 34,
	}, {
		// A statement that names the none value reads its group.
		name:  "sort over a literal none value",
		query: `SELECT t.id FROM titles t INDEXED BY titles_collection WHERE t.collection_id=0 ORDER BY t.v`,
		sort:  20,
	}, {
		// A WITHOUT ROWID table's primary key is an index: an equality on
		// its leading column reads that value's whole list.
		name:  "sort over an equality read on a WITHOUT ROWID primary key",
		query: `SELECT g.item_ref FROM grams g WHERE g.gram=? ORDER BY g.v`,
		sort:  30,
	}, {
		name:  "sort over unique lookups",
		query: `SELECT i.item_ref FROM items i WHERE i.item_ref IN (?,?) ORDER BY i.released`,
		sort:  1,
	}, {
		name:  "range with no equality",
		query: `SELECT w.rating_key FROM watch w WHERE w.rating_key>? ORDER BY w.v`,
		scan:  13, sort: 13,
	}, {
		name:  "full scan and sort of an aliased table",
		query: `SELECT i.item_ref FROM items i ORDER BY i.released`,
		scan:  30, sort: 30,
	}, {
		name:  "full index walk into a sort",
		query: `SELECT a.item_ref FROM posting a INDEXED BY posting_released GROUP BY a.item_ref ORDER BY a.released`,
		sort:  60,
	}, {
		// A subquery named like a table elsewhere does not hide a real scan
		// of that table in another scope.
		name: "table scan beside a subquery of the same name",
		query: `SELECT x.item_ref FROM (SELECT item_ref FROM items ORDER BY released LIMIT ?) x
			UNION ALL SELECT x.item_ref FROM items x WHERE x.level+0=?`,
		scan: 60, sort: 30,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			work, _, err := newRouteSweepPlans(db).sqlite(t.Context(), db, tc.query)
			if err != nil {
				t.Fatal(err)
			}
			if got := (perfharness.SweepWork{ScanRows: work.ScanRows, SortRows: work.SortRows}); got.ScanRows != tc.scan || got.SortRows != tc.sort {
				t.Errorf("scan %d sort %d, want scan %d sort %d\n%s", got.ScanRows, got.SortRows, tc.scan, tc.sort, routeSweepTestPlan(t, db, tc.query))
			}
		})
	}
}

func routeSweepTestPlan(t *testing.T, db *sql.DB, query string) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, make([]any, 16)[:sqlParams(query)]...)
	if err != nil {
		return err.Error()
	}
	defer rows.Close()
	var out string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if rows.Scan(&id, &parent, &unused, &detail) == nil {
			out += fmt.Sprintf("%d %d %s\n", id, parent, detail)
		}
	}
	return out
}

func sqlParams(query string) int {
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
		}
	}
	return n
}

// A read's measured steps follow the rows its own arguments make it read:
// a range by its bounds, a correlated subquery by its outer rows. A range
// sized from its whole index without its bounds reads no more than that.
func TestRouteSweepSQLiteReadSteps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "steps.db")
	setup, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE items(item_ref TEXT PRIMARY KEY, released INT)`,
		`CREATE TABLE grams(gram TEXT, item_ref TEXT, v INT, PRIMARY KEY(gram, item_ref)) WITHOUT ROWID`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<400)
		 INSERT INTO items SELECT 'i'||i, i FROM n`,
		// 'c' lists 4 items, 'm' every item.
		`INSERT INTO grams SELECT 'c', item_ref, released FROM items WHERE released<=4
		 UNION ALL SELECT 'm', item_ref, released FROM items`,
		`ANALYZE`,
	} {
		if _, err := setup.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := setup.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenSQLitePlanReader(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	measure := func(query string, args ...any) perfharness.SweepWork {
		t.Helper()
		work, err := newRouteSweepPlans(db).measure(t.Context(), []store.StatementStat{{SQL: query, Count: 1, Args: [][]any{args}}})
		if err != nil {
			t.Fatal(err)
		}
		return work
	}
	const rangeRead = `SELECT g.item_ref FROM grams g WHERE g.gram>? AND g.gram<? ORDER BY g.v`
	few, all := measure(rangeRead, "b", "d"), measure(rangeRead, "b", "n")
	if few.ReadSteps == 0 || all.ReadSteps <= few.ReadSteps {
		t.Errorf("range read steps %d for 4 rows, %d for 404", few.ReadSteps, all.ReadSteps)
	}
	if few.SortRows > few.ReadSteps || few.SortRows >= 404 {
		t.Errorf("a 4-row range is sized as %d sort rows (%d steps)", few.SortRows, few.ReadSteps)
	}
	const perRow = `SELECT i.item_ref, (SELECT COUNT(*) FROM grams g WHERE g.gram='m' AND g.item_ref>=i.item_ref) FROM items i WHERE i.released<?`
	if small, large := measure(perRow, int64(10)), measure(perRow, int64(100)); small.ReadSteps == 0 || large.ReadSteps < 5*small.ReadSteps {
		t.Errorf("a correlated subquery over 9 then 99 outer rows took %d then %d steps", small.ReadSteps, large.ReadSteps)
	}
}

func TestRouteSweepLockingReadPlan(t *testing.T) {
	plan := sweepPostgresNode{Type: "Limit", Children: []sweepPostgresNode{{Type: "LockRows"}}}
	if !plan.lockingRead() {
		t.Fatal("nested LockRows was not recognized")
	}
	plan.Children = append(plan.Children, sweepPostgresNode{Type: "ModifyTable"})
	if plan.lockingRead() {
		t.Fatal("a modifying CTE must not enable read-write replay")
	}
}

func TestRouteSweepPostgresLockingReads(t *testing.T) {
	dsn := os.Getenv(store.TestPostgresEnv)
	if dsn == "" {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	db, err := store.OpenTestPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "CREATE TABLE sweep_locks (id BIGINT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO sweep_locks VALUES (1), (2)"); err != nil {
		t.Fatal(err)
	}
	plans := newRouteSweepPlans(db)
	for _, tc := range []struct {
		query string
		locks bool
	}{
		{"SELECT id FROM sweep_locks WHERE id=? FOR KEY SHARE", true},
		{"SELECT id FROM sweep_locks WHERE id=? LIMIT 1 FOR UPDATE", true},
		{"SELECT id, 'FOR UPDATE' FROM sweep_locks WHERE id=?", false},
	} {
		for _, id := range []int64{1, 2} {
			work, err := plans.measure(ctx, []store.StatementStat{{SQL: tc.query, Count: 1, Args: [][]any{{id}}}})
			if err != nil {
				t.Fatalf("%s: %v", tc.query, err)
			}
			if plans.work[tc.query].lockingRead != tc.locks || work.ReadSteps < 1 {
				t.Fatalf("%s: locking read %v, measured rows %d", tc.query, plans.work[tc.query].lockingRead, work.ReadSteps)
			}
		}
	}
	// The next writer must be able to take both locks immediately.
	if _, err := db.ExecContext(ctx, "SELECT id FROM sweep_locks FOR UPDATE NOWAIT"); err != nil {
		t.Fatal(err)
	}
}
