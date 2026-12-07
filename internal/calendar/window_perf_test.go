package calendar

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/frontend"
	_ "github.com/braedonsaunders/ether/internal/notinterested"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	_ "github.com/braedonsaunders/ether/internal/watchlist"
)

func TestViewerCalendarWindowQueryShape(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	const series = `WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<25000) `
	for _, q := range []struct {
		query string
		args  []any
	}{
		{series + `INSERT INTO catalog_titles(key,type,title,released_ts,popularity)
			SELECT 1000000000000000+n,'movie','Film',CAST(? AS BIGINT),10 FROM seq`, []any{day(1).AddDate(-1, 0, 0).Unix()}},
		{series + `INSERT INTO catalog_titles(key,type,title,show_key,show_tmdb,season,released_ts)
			SELECT 3000000000000001+CAST(n AS BIGINT)*10000,'season','Season',
				2000000000000000+n,n,1,
				CASE WHEN n<=350 THEN CAST(? AS BIGINT) ELSE CAST(? AS BIGINT) END FROM seq`, []any{day(16).Unix(), day(1).AddDate(-1, 0, 0).Unix()}},
		{series + `INSERT INTO catalog_titles(key,type,title,show_key,show_tmdb,season,episode,released_ts)
			SELECT 4000000000010001+CAST(n AS BIGINT)*10000000,'episode','Pilot',
				2000000000000000+n,n,1,1,CAST(? AS BIGINT) FROM seq WHERE n>350`, []any{day(1).AddDate(-1, 0, 0).Unix()}},
		{series + `INSERT INTO catalog_home_release(key,checked,earliest_ts)
			SELECT 1000000000000000+n,1,CAST(? AS BIGINT) FROM seq`, []any{day(1).AddDate(-1, 0, 0).Unix()}},
		{`ANALYZE catalog_titles`, nil}, {`ANALYZE catalog_home_release`, nil},
	} {
		if _, err := db.ExecContext(ctx, q.query, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	state := state.New(db, state.Options{})
	service := New(Options{Catalog: cat})
	request, stats := store.WithQueryStats(ctx)
	from, to := day(1), day(30)
	rows, err := service.ViewerWindow(request, frontend.ReleaseCalendarQuery{Start: from, End: to, Filter: "mine", Personal: true}, nil,
		func(titles []core.Title) (map[core.RatingKey]bool, error) {
			t.Fatalf("viewer without interests reached visibility with %d candidates", len(titles))
			return nil, nil
		},
		func(keys []core.RatingKey) (map[core.RatingKey]bool, error) {
			return state.CalendarFollowed(request, 1, keys)
		},
		func(keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
			if len(keys) < 350 {
				t.Fatalf("fixture did not exercise the dated candidate window: %d keys", len(keys))
			}
			return state.PageUserData(request, 1, keys)
		})
	if err != nil || len(rows) != 0 {
		t.Fatalf("calendar = %d entries, %v", len(rows), err)
	}
	if stats.Queries() > 16 || stats.Rows() > 400 {
		t.Fatalf("unbounded calendar work: %d statements, %d rows", stats.Queries(), stats.Rows())
	}

	// Rows returned cannot detect a wide scan inside SQL. Replay the actual
	// window statements and check that the planner constrains date by index.
	var plans int
	for _, stmt := range stats.Statements() {
		if !strings.HasPrefix(stmt.SQL, "SELECT t.key,") || !strings.HasSuffix(stmt.SQL, "LIMIT ?") {
			continue
		}
		plans++
		checkCalendarDatePlan(t, db, stmt.SQL, from.Unix(), to.AddDate(0, 0, 1).Unix(), maxEntries)
	}
	if plans < 4 {
		t.Fatalf("only saw %d date plans", plans)
	}
}

func checkCalendarDatePlan(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	pg := store.DialectOf(db) == store.Postgres
	prefix := "EXPLAIN QUERY PLAN "
	if pg {
		prefix = "EXPLAIN "
	}
	rows, err := db.QueryContext(t.Context(), prefix+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	var bounded bool
	for rows.Next() {
		var step string
		dest := []any{&step}
		if !pg {
			var id, parent, unused int
			dest = []any{&id, &parent, &unused, &step}
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&plan, step)
		date := strings.Contains(step, "released_ts") || strings.Contains(step, "earliest_ts")
		bounded = bounded || date && (pg && strings.Contains(step, "Index Cond:") || !pg && strings.Contains(step, "SEARCH"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !bounded || strings.Contains(plan.String(), "Seq Scan") || strings.Contains(plan.String(), "SCAN t") || strings.Contains(plan.String(), "SCAN h") {
		t.Fatalf("calendar date query bypassed a bounded lookup:\n%s", plan.String())
	}
}
