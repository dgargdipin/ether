package calendar

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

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
		{`INSERT INTO catalog_episode_order(show_key,provider,order_kind) VALUES(2000000000000001,'tvdb','dvd')`, nil},
		{series + `INSERT INTO catalog_order_seasons(show_key,provider,order_kind,season,season_key,title,summary,poster,air_date,episode_count)
			SELECT 2000000000000000+n,'tvdb','dvd',1,3000000000000001+CAST(n AS BIGINT)*10000,
				'Season','','','2025-11-01',1 FROM seq`, nil},
		{series + `INSERT INTO catalog_order_episodes(show_key,provider,order_kind,season,episode,episode_key,absolute,air_date)
			SELECT 2000000000000000+n,'tvdb','dvd',1,1,4000000000010001+CAST(n AS BIGINT)*10000000,
				1,'2025-11-01' FROM seq`, nil},
		{series + `INSERT INTO catalog_episode_provider_air(key,air_ts)
			SELECT 4000000000010001+CAST(n AS BIGINT)*10000000,CAST(? AS BIGINT) FROM seq`,
			[]any{day(1).AddDate(-1, 0, 0).Unix()}},
		{`ANALYZE catalog_episode_provider_air`, nil},
		{`ANALYZE catalog_order_episodes`, nil}, {`ANALYZE catalog_order_seasons`, nil},
		{`ANALYZE catalog_titles`, nil}, {`ANALYZE catalog_home_release`, nil},
	} {
		if _, err := db.ExecContext(ctx, q.query, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	state := state.New(db, state.Options{})
	service := New(Options{Catalog: cat})
	from, to := day(1), day(30)

	// A personal calendar starts from what the viewer follows. A viewer with
	// no interests and no picks reads its interests once and nothing else,
	// however many mirrored titles are dated in the window.
	personal, personalStats := store.WithQueryStats(ctx)
	rows, err := service.ViewerWindow(personal, frontend.ReleaseCalendarQuery{Start: from, End: to, Filter: "mine", Personal: true}, nil,
		func() ([]core.RatingKey, error) {
			return state.CalendarInterests(personal, 1, true)
		},
		func(titles []core.Title) (map[core.RatingKey]bool, error) {
			t.Fatalf("viewer without interests reached visibility with %d candidates", len(titles))
			return nil, nil
		},
		func(keys []core.RatingKey) (map[core.RatingKey]bool, error) {
			t.Fatalf("viewer without interests read follows for %d candidates", len(keys))
			return nil, nil
		},
		func(keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
			t.Fatalf("viewer without interests read watch data for %d candidates", len(keys))
			return nil, nil
		})
	if err != nil || len(rows) != 0 {
		t.Fatalf("personal calendar = %d entries, %v", len(rows), err)
	}
	if personalStats.Queries() > 1 || personalStats.Rows() > 0 {
		t.Fatalf("personal calendar read the dated window: %d statements, %d rows", personalStats.Queries(), personalStats.Rows())
	}

	// A filtered catalogue calendar reads the dated window by index.
	request, stats := store.WithQueryStats(ctx)
	rows, err = service.ViewerWindow(request, frontend.ReleaseCalendarQuery{Start: from, End: to, Filter: "following"}, nil, nil,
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
	var titlePlans, orderPlans int
	until := to.AddDate(0, 0, 1)
	for _, stmt := range stats.Statements() {
		if !strings.HasPrefix(stmt.SQL, "SELECT t.key,") {
			continue
		}
		switch {
		case strings.Contains(stmt.SQL, ",p.air_date FROM ("):
			orderPlans++
			checkCalendarDatePlan(t, db, stmt.SQL, until.Format(time.DateOnly), from.Format(time.DateOnly), 0)
		case strings.Contains(stmt.SQL, "ORDER BY") && (strings.Contains(stmt.SQL, ",t.released_ts FROM") ||
			strings.Contains(stmt.SQL, ",p.air_ts FROM") || strings.Contains(stmt.SQL, ",h.earliest_ts FROM")):
			titlePlans++
			checkCalendarDatePlan(t, db, stmt.SQL, until.Unix(), from.Unix(), 0)
		}
	}
	if titlePlans != 4 || orderPlans != 2 {
		t.Fatalf("saw %d title and %d order date plans, want 4 and 2", titlePlans, orderPlans)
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
		date := strings.Contains(step, "released_ts") || strings.Contains(step, "earliest_ts") || strings.Contains(step, "air_date") || strings.Contains(step, "air_ts")
		bounded = bounded || date && strings.Contains(step, "<") && strings.Contains(step, ">") && (pg && strings.Contains(step, "Index Cond:") || !pg && strings.Contains(step, "SEARCH"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !bounded || strings.Contains(plan.String(), "Seq Scan") || strings.Contains(plan.String(), "SCAN t") || strings.Contains(plan.String(), "SCAN h") || strings.Contains(plan.String(), "SCAN p USING") {
		t.Fatalf("calendar date query bypassed a bounded lookup:\n%s", plan.String())
	}
}
