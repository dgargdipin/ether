package store

import (
	"database/sql/driver"
	"path/filepath"
	"sync/atomic"
	"testing"

	"modernc.org/sqlite"
)

func TestPlanOnceLeavesLiteralsAlone(t *testing.T) {
	db := OpenTest(t)
	const query = `SELECT '?', "a?" /* ? */ FROM t WHERE a=? AND b IN (?,?)`
	want := `SELECT '?', "a?" /* ? */ FROM t WHERE a=+? AND b IN (+?,+?)`
	if DialectOf(db) == Postgres {
		want = query
	}
	if got := PlanOnce(db, query); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// With statistics on an index SQLite plans a kept statement again for every
// new value bound to it. The planner evaluates a constant function compared
// with that index, so the function counts the plans.
func TestPlanOnceRunsAKeptStatementWithoutPlanningItAgain(t *testing.T) {
	var calls atomic.Int64
	sqlite.MustRegisterDeterministicScalarFunction("test_plan_once_group", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		calls.Add(1)
		return args[0], nil
	})
	dir := t.TempDir()
	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE planned(id INTEGER PRIMARY KEY, grp INTEGER);
		CREATE INDEX planned_grp ON planned(grp);
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<2100)
		INSERT INTO planned SELECT i,i%7 FROM n;
		ANALYZE planned`); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenSQLiteReader(filepath.Join(dir, "ether.db"), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	conn, err := reader.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	const runs = 20
	cost := func(query string) int64 {
		t.Helper()
		stmt, err := conn.PrepareContext(t.Context(), query)
		if err != nil {
			t.Fatal(err)
		}
		defer stmt.Close()
		var before int64
		for i := range runs + 1 {
			if i == 1 {
				before = calls.Load()
			}
			var got int
			if err := stmt.QueryRowContext(t.Context(), i%7).Scan(&got); err != nil {
				t.Fatal(err)
			}
			want := 0
			if i%7 == 3 {
				want = 300
			}
			if got != want {
				t.Fatalf("group %d has %d rows, want %d", i%7, got, want)
			}
		}
		return calls.Load() - before
	}
	const query = `SELECT COUNT(*) FROM planned WHERE grp=? AND grp=test_plan_once_group(3)`
	plain, once := cost(query), cost(PlanOnce(reader, query))
	if plain-once < runs {
		t.Fatalf("%d runs called the function %d times as written and %d times planned once, want one plan less for each run", runs, plain, once)
	}
}
