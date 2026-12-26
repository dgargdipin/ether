package app

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

// coldStartWritesEnv turns on TestColdStartWritesSettle. It needs the route
// sweep's fixture (generated in place, or ETHER_ROUTE_SWEEP_SQLITE_FIXTURES)
// and, for PostgreSQL, ETHER_PERF_GATE_PG.
const coldStartWritesEnv = "ETHER_COLD_START_WRITES"

// coldStartIdleEnv overrides the idle window, in seconds (default 120).
const coldStartIdleEnv = "ETHER_COLD_START_IDLE_SECONDS"

// TestColdStartWritesSettle replays one route sweep cold life and counts,
// per table, every row the App inserts, updates or deletes: while it starts
// (until waitForIdle), then while it sits idle, then while the sweep's
// set-up requests and the Plex decision routes (GET and HEAD) run. Once
// start-up has settled, the idle window and the reads must change nothing.
// PostgreSQL counts come from pg_stat_user_tables; SQLite counts come from
// audit triggers installed on every table before the cold start.
func TestColdStartWritesSettle(t *testing.T) {
	if os.Getenv(coldStartWritesEnv) == "" {
		t.Skipf("set %s to measure a cold start's writes", coldStartWritesEnv)
	}
	idle := 2 * time.Minute
	if raw := os.Getenv(coldStartIdleEnv); raw != "" {
		d, err := time.ParseDuration(raw + "s")
		if err != nil {
			t.Fatal(err)
		}
		idle = d
	}
	small, _ := routeSweepScales("quick")
	runPerfScale(t, "route_small", small, false, func(ctx context.Context, initial *App, opts Options, viewers []perfharness.Viewer, _ string) {
		measureColdStartWrites(t, ctx, initial, opts, viewers, small, idle)
	})
}

type tableWrites map[string]int64 // "table op" -> rows

func (w tableWrites) minus(before tableWrites) tableWrites {
	out := tableWrites{}
	for k, v := range w {
		if d := v - before[k]; d != 0 {
			out[k] = d
		}
	}
	return out
}

func (w tableWrites) String() string {
	if len(w) == 0 {
		return "none"
	}
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(w)) {
		parts = append(parts, fmt.Sprintf("%s %+d", k, w[k]))
	}
	return strings.Join(parts, ", ")
}

func measureColdStartWrites(t *testing.T, ctx context.Context, initial *App, opts Options, viewers []perfharness.Viewer, scale perfharness.Scale, idle time.Duration) {
	// The sweep's fixture life: seed through the App, settle, seal.
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.Header.Get("X-Api-Key") == "route-sweep-arr" {
			switch r.URL.Path {
			case "/fixture-arr/api/v3/rootfolder":
				_, _ = w.Write([]byte(`[{"id":1,"path":"/fixture/movies"}]`))
				return
			case "/fixture-arr/api/v3/qualityprofile":
				_, _ = w.Write([]byte(`[{"id":1,"name":"Fixture quality"}]`))
				return
			case "/fixture-arr/api/v3/tag", "/fixture-arr/api/v3/movie":
				_, _ = w.Write([]byte(`[]`))
				return
			}
		}
		initial.Handler().ServeHTTP(w, r)
	}))
	defer fixture.Close()
	initial.frontends.start(ctx, fixture.Listener.Addr())
	if _, err := seedRouteSweepMCP(ctx, initial, viewers, fixture.URL); err != nil {
		t.Fatal(err)
	}
	if err := seedRouteSweepApp(ctx, initial, viewers, opts.DataDir, scale); err != nil {
		t.Fatal(err)
	}
	surfaces := map[string]bool{"plex": true, "jellyfin": true, "emby": true, "vela": true, "console": true}
	inventory := perfMatrixInventory(t, initial, surfaces, nil, true)
	if err := initial.waitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	database := initial.cfg.Read().Database.URL
	sqlitePath := filepath.Join(opts.DataDir, "ether.db")
	if database == "" {
		var busy, log, done int
		if err := initial.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &done); err != nil || busy != 0 {
			t.Fatalf("fixture checkpoint: busy=%d err=%v", busy, err)
		}
	}
	initial.Close()

	var count func() tableWrites
	if database == "" {
		count = installSQLiteWriteAudit(t, ctx, sqlitePath)
	} else {
		count = postgresWriteCounts(t, ctx, database)
	}

	// One cold life, as a sweep worker starts it.
	var serving sync.RWMutex
	var active *App
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serving.RLock()
		defer serving.RUnlock()
		if active == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		active.Handler().ServeHTTP(w, r)
	}))
	defer server.Close()
	before := count()
	appCtx, stop := context.WithCancel(ctx)
	defer stop()
	a, err := New(appCtx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.catalog.FreezeCacheMinute()
	a.frontends.start(appCtx, server.Listener.Addr())
	recent := map[string]PerfTraceRecord{}
	a.perf.mu.Lock()
	a.perf.asyncTrace = true
	a.perf.sweepCollect = true
	a.perf.sweepSettle = func(wait context.Context) bool { return a.waitForIdle(wait) == nil }
	a.perf.sweepTrace = func(rec PerfTraceRecord) { recent[rec.Tag] = rec }
	a.perf.mu.Unlock()
	if err := a.waitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	a.catalog.CatalogueSourcesChanged()
	serving.Lock()
	active = a
	serving.Unlock()
	settled := count()
	t.Logf("start-up, until waitForIdle: %s", settled.minus(before))

	time.Sleep(idle)
	idled := count()
	idleWrites := idled.minus(settled)
	t.Logf("idle %s after waitForIdle: %s", idle, idleWrites)

	runner := perfharness.NewRunner(server.Listener.Addr().(*net.TCPAddr).Port, true, viewers)
	defer runner.Close()
	runner.SetRequestTime(perfGateNow())
	runner.SetTimeout(routeSweepHangTimeout)
	include := func(key perfharness.SweepKey) bool {
		return key.Surface == "plex" && strings.Contains(key.Pattern, "/transcode/universal/decision") && key.Variant == ""
	}
	worker := perfharness.SweepWorker{
		Port: server.Listener.Addr().(*net.TCPAddr).Port,
		Cold: func(bool) error { return nil },
		IssueWebCode: func(ctx context.Context, viewerID int64) (string, error) {
			grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil, a.cfg)
			if err != nil {
				return "", err
			}
			return grants.IssueWebCode(ctx, viewerID)
		},
		Trace: func(tag string) (perfharness.TraceRecord, perfharness.SweepWork, error) {
			a.perf.waitTraces()
			a.perf.mu.Lock()
			rec := recent[tag]
			clear(recent)
			a.perf.mu.Unlock()
			return perfharness.TraceRecord{
				Registration: rec.Registration, Unsettled: rec.Unsettled, Tag: rec.Tag, Method: rec.Method,
				Status: rec.Status, Queries: rec.Queries, Reads: rec.Reads, Writes: rec.Writes,
				WriteTransactions: rec.WriteTransactions, Rows: rec.Rows, DBTime: rec.DBTime,
			}, perfharness.SweepWork{}, nil
		},
	}
	results, err := runner.SweepRoutes(ctx, viewers[0], viewers[1], viewers[perfharness.RestrictedViewer], inventory, filepath.Join("..", "conform", "profiles"), routeSweepSkips(), nil, include, nil,
		func() ([]perfharness.SweepWorker, error) { return []perfharness.SweepWorker{worker}, nil },
		func(perfharness.SweepKey, perfharness.SweepSample) {})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range slices.SortedFunc(maps.Keys(results), func(x, y perfharness.SweepKey) int {
		return strings.Compare(fmt.Sprint(x), fmt.Sprint(y))
	}) {
		s := results[key]
		t.Logf("measured %s %s %s %s: status %d, writes %d, write transactions %d %s%s", key.Client, key.Method, key.Pattern, key.Phase,
			s.Status, s.Trace.Writes, s.Trace.WriteTransactions, s.Issue, s.Skip)
		if s.Trace.Writes+s.Trace.WriteTransactions != 0 {
			t.Errorf("%s %s %s wrote in its request", key.Method, key.Pattern, key.Phase)
		}
	}
	if err := a.waitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	requested := count()
	t.Logf("sweep set-up and decision requests: %s", requested.minus(idled))
	time.Sleep(idle / 4)
	after := count()
	afterWrites := after.minus(requested)
	t.Logf("idle %s after the requests: %s", idle/4, afterWrites)
	logColdStartRows(t, ctx, a.db, `SELECT type||' '||subject_id||' occurrences='||occurrences||' status='||status FROM problems ORDER BY last_seen DESC LIMIT 10`)
	logColdStartRows(t, ctx, a.db, `SELECT source||'='||sort_key FROM vault_library_source_names ORDER BY source`)
	if len(idleWrites) != 0 {
		t.Errorf("the settled App wrote while idle: %s", idleWrites)
	}
	_ = afterWrites // work the requests started (set-up includes sign-ins and plays); reported above

	// A second cold life on the first one's database: an App that starts
	// again with nothing changed must settle to the same state without
	// rewriting it.
	serving.Lock()
	active = nil
	serving.Unlock()
	stop()
	a.perf.waitTraces()
	a.Close()
	before = count()
	appCtx2, stop2 := context.WithCancel(ctx)
	defer stop2()
	b, err := New(appCtx2, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	b.frontends.start(appCtx2, server.Listener.Addr())
	if err := b.waitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	settled = count()
	t.Logf("second life, start-up until waitForIdle: %s", settled.minus(before))
	time.Sleep(idle)
	idleWrites = count().minus(settled)
	t.Logf("second life, idle %s after waitForIdle: %s", idle, idleWrites)
	if len(idleWrites) != 0 {
		t.Errorf("the settled second life wrote while idle: %s", idleWrites)
	}
}

// installSQLiteWriteAudit adds a counting trigger for every insert, update
// and delete on every ordinary table, and returns the counts reader.
func installSQLiteWriteAudit(t *testing.T, ctx context.Context, path string) func() tableWrites {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.ExecContext(ctx, `CREATE TABLE zz_write_audit(tbl TEXT NOT NULL, op TEXT NOT NULL, n INTEGER NOT NULL, PRIMARY KEY(tbl, op)) WITHOUT ROWID`); err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name<>'zz_write_audit' AND sql NOT LIKE 'CREATE VIRTUAL%'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	installed := 0
	for _, table := range tables {
		ok := true
		for _, op := range []struct{ name, event string }{{"ins", "INSERT"}, {"upd", "UPDATE"}, {"del", "DELETE"}} {
			q := fmt.Sprintf(`CREATE TRIGGER "zz_audit_%s_%s" AFTER %s ON "%s" BEGIN INSERT INTO zz_write_audit(tbl,op,n) VALUES('%s','%s',1) ON CONFLICT(tbl,op) DO UPDATE SET n=n+1; END`,
				table, op.name, op.event, table, table, op.name)
			if _, err := db.ExecContext(ctx, q); err != nil {
				ok = false // FTS shadow tables refuse triggers; their owners are counted.
				break
			}
		}
		if ok {
			installed++
		}
	}
	t.Logf("SQLite write audit on %d of %d tables", installed, len(tables))
	return func() tableWrites {
		out := tableWrites{}
		rows, err := db.QueryContext(ctx, `SELECT tbl, op, n FROM zz_write_audit`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var table, op string
			var n int64
			if err := rows.Scan(&table, &op, &n); err != nil {
				t.Fatal(err)
			}
			out[table+" "+op] = n
		}
		return out
	}
}

// postgresWriteCounts reads pg_stat_user_tables once every backend has had
// time to report its counters (PostgreSQL flushes an idle backend's stats
// within ten seconds).
func postgresWriteCounts(t *testing.T, ctx context.Context, database string) func() tableWrites {
	t.Helper()
	db, err := sql.Open(store.PostgresDriverName, database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return func() tableWrites {
		time.Sleep(11 * time.Second)
		out := tableWrites{}
		rows, err := db.QueryContext(ctx, `SELECT relname, n_tup_ins, n_tup_upd, n_tup_del FROM pg_stat_user_tables`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var table string
			var ins, upd, del int64
			if err := rows.Scan(&table, &ins, &upd, &del); err != nil {
				t.Fatal(err)
			}
			for op, n := range map[string]int64{"ins": ins, "upd": upd, "del": del} {
				if n != 0 {
					out[table+" "+op] = n
				}
			}
		}
		return out
	}
}

func logColdStartRows(t *testing.T, ctx context.Context, db *sql.DB, query string) {
	t.Helper()
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		t.Logf("%s: %v", query, err)
		return
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Logf("%s: %v", query, err)
			return
		}
		out = append(out, line)
	}
	t.Logf("%s:\n  %s", query, strings.Join(out, "\n  "))
}
