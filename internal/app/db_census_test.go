package app

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

// The idle database census.
//
// Every other database gate measures a request. These tests boot the whole
// server as production does, on the route sweep's two library sizes, and
// run it on a fake clock (testing/synctest) with nobody asking for anything:
// whatever reaches the database then is background work, counted by the
// origin that started it (store.StartCensus, perftrace.WithOrigin).
//
// Beta 8's flows engine opened a write transaction every second with no
// flows at all. The writer gate took it for a client and cancelled an
// online index build for it, again and again, for five hours. An idle
// server must not write, must not begin a transaction, and must not read
// more on a larger library. The census names the loop that did, and CI
// treats those work budgets as diagnostics while gating writer priority.
//
// The fixtures are the route sweep's (ETHER_ROUTE_SWEEP_SQLITE_FIXTURES, or
// with ETHER_PERF_GATE_PG the restored ether_gate_route_*_fixture databases
// when ETHER_ROUTE_SWEEP_PG_FIXTURE_DIGEST is set). Without them the tests
// skip locally and fail the CI census.

const (
	// dbCensusSettleEnv and dbCensusWindowEnv override, in minutes of fake
	// time, how long start-up may settle and how long the census counts.
	dbCensusSettleEnv = "ETHER_DB_CENSUS_SETTLE_MINUTES"
	dbCensusWindowEnv = "ETHER_DB_CENSUS_WINDOW_MINUTES"
	// dbCensusReportEnv names a file that receives the census tables.
	dbCensusReportEnv = "ETHER_DB_CENSUS_REPORT"
)

// censusAllowance is a reviewed exception: background work an idle server
// may do. Each bound is per hour of idle time and must not grow with the
// library.
type censusAllowance struct {
	origin string
	reason string
	// Per hour: transactions begun (read or write), write statements and
	// SQLite writer turns.
	transactions, writes, turns int64
}

// idleCensusAllowlist is every exception, each with its reason. Add one
// only after review: an entry here is background work that every idle
// server does forever.
var idleCensusAllowlist = []censusAllowance{}

func censusAllowanceFor(origin string) (censusAllowance, bool) {
	for _, a := range idleCensusAllowlist {
		if a.origin == origin {
			return a, true
		}
	}
	return censusAllowance{}, false
}

type censusScale struct {
	name    string // "1x" or "10x"
	fixture string // the route sweep's name for it: small or large
}

var censusScales = []censusScale{{"1x", "small"}, {"10x", "large"}}

func censusMinutes(t *testing.T, env string, fallback int) time.Duration {
	t.Helper()
	raw := os.Getenv(env)
	if raw == "" {
		return time.Duration(fallback) * time.Minute
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		t.Fatalf("%s must be a positive number of minutes", env)
	}
	return time.Duration(n) * time.Minute
}

// censusBackend says which fixtures the census runs on, or skips.
func censusBackend(t *testing.T) string {
	t.Helper()
	missing := func(format string, args ...any) {
		t.Helper()
		if os.Getenv(perfCIReleaseGateEnv) == "1" {
			t.Fatalf(format, args...)
		}
		t.Skipf(format, args...)
	}
	if os.Getenv(PerfGatePGEnv) != "" {
		if os.Getenv(routeSweepPGFixtureDigestEnv) == "" && os.Getenv(routeSweepSQLiteFixturesEnv) == "" {
			missing("the PostgreSQL census needs restored route sweep fixtures (%s) or SQLite ones to copy (%s)", routeSweepPGFixtureDigestEnv, routeSweepSQLiteFixturesEnv)
		}
		return "postgres"
	}
	if os.Getenv(routeSweepSQLiteFixturesEnv) == "" {
		missing("the census needs the route sweep's SQLite fixtures (%s)", routeSweepSQLiteFixturesEnv)
	}
	return "sqlite"
}

// prepareCensusDataDir makes dir a server's data directory on a copy of a
// route sweep fixture, configured as the sweep configures it, and returns
// the owner. Nothing it opens stays open: the server opens everything again
// inside its bubble, so that every database wait is the bubble's own.
func prepareCensusDataDir(t *testing.T, dir string, backend string, scale censusScale, change func(*sql.DB)) perfharness.Viewer {
	t.Helper()
	ctx := t.Context()
	name := "route_" + scale.fixture
	if backend == "postgres" && os.Getenv(routeSweepPGFixtureDigestEnv) != "" {
		installRouteSweepPGFixtureKey(t, dir, name)
		configurePerfScale(t, dir, true, nil)
		databaseURL := censusPostgresCopy(t, routeSweepPGFixtureURL(t, name))
		setCensusDatabase(t, dir, databaseURL)
		return mintCensusOwner(t, databaseURL, change)
	}
	configurePerfScale(t, dir, true, nil)
	src := filepath.Join(os.Getenv(routeSweepSQLiteFixturesEnv), scale.fixture+".db")
	// Prepare beside dir: the store keeps one writer gate per file path,
	// and the server's must be made inside its bubble.
	staging := t.TempDir()
	if err := cloneFile(src, filepath.Join(staging, "ether.db")); err != nil {
		t.Fatalf("copying SQLite fixture %s: %v", src, err)
	}
	db, err := store.Open(ctx, staging)
	if err != nil {
		t.Fatal(err)
	}
	viewers, err := perfharness.MintCredentials(ctx, db, 1)
	if err != nil {
		t.Fatal(err)
	}
	if change != nil && backend == "sqlite" {
		change(db)
	}
	if _, err := db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := moveFile(filepath.Join(staging, "ether.db"), filepath.Join(dir, "ether.db")); err != nil {
		t.Fatal(err)
	}
	if backend == "postgres" {
		// Copy the prepared library into a database of its own, as the
		// performance gate does, and run it as a single server.
		t.Cleanup(perfGatePostgres(t, store.WithDisposablePostgresCopy(ctx), dir, "census_"+scale.name, os.Getenv(PerfGatePGEnv), true))
		cfg, err := config.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		databaseURL := cfg.Get().Database.URL
		cfg.Close()
		setCensusDatabase(t, dir, databaseURL)
		if change != nil {
			pg, err := store.OpenPostgresMonitor(databaseURL)
			if err != nil {
				t.Fatal(err)
			}
			change(pg)
			pg.Close()
		}
	}
	return viewers[0]
}

// censusPostgresCopy clones a restored fixture database, so the census never
// changes the database the route sweep replays.
func censusPostgresCopy(t *testing.T, fixtureURL string) string {
	t.Helper()
	ctx := t.Context()
	admin, err := sql.Open(store.PostgresDriverName, os.Getenv(PerfGatePGEnv))
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(fixtureURL)
	if err != nil {
		t.Fatal(err)
	}
	template := strings.TrimPrefix(u.Path, "/")
	copyName := fmt.Sprintf("ether_census_%d", time.Now().UnixNano())
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+sweepQuoteIdentifier(copyName)+" TEMPLATE "+sweepQuoteIdentifier(template)); err != nil {
		admin.Close()
		t.Fatalf("copying %s: %v", template, err)
	}
	t.Cleanup(func() {
		defer admin.Close()
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := dropRouteSweepDatabase(cleanup, admin, copyName); err != nil {
			t.Error(err)
		}
	})
	u.Path, u.RawPath = "/"+copyName, ""
	return u.String()
}

func setCensusDatabase(t *testing.T, dir, databaseURL string) {
	t.Helper()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.Update(func(c *config.Config) error {
		c.Database = config.Database{Driver: config.DatabasePostgres, URL: databaseURL, Mode: config.DatabaseModeStandalone}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func mintCensusOwner(t *testing.T, databaseURL string, change func(*sql.DB)) perfharness.Viewer {
	t.Helper()
	db, err := store.OpenPostgresMonitor(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	viewers, err := perfharness.MintCredentials(t.Context(), db, 1)
	if err != nil {
		t.Fatal(err)
	}
	if change != nil {
		change(db)
	}
	return viewers[0]
}

// withoutInternet makes every host name fail to resolve until the test
// ends. A connection to the internet would wait on a socket, which stops a
// synctest bubble's clock, and a server measured at idle must not depend on
// what the internet answers. The bubble's own network (bubbleNet) dials
// addresses, which need no lookup.
func withoutInternet(t *testing.T) {
	t.Helper()
	previous := net.DefaultResolver
	refuse := &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("the idle census server has no internet")
	}}
	// The resolver reads the system's configuration once per process and
	// keeps a channel with it: made inside a bubble, a later bubble could
	// not use it. Read it here, outside any.
	_, _ = refuse.LookupHost(context.Background(), "census.invalid")
	net.DefaultResolver = refuse
	t.Cleanup(func() { net.DefaultResolver = previous })
}

// idleServer is a whole server running in a synctest bubble.
type idleServer struct {
	t      *testing.T
	a      *App
	net    *bubbleNet
	front  *frontDoor
	owner  perfharness.Viewer
	log    *lockedBuffer
	ctx    context.Context // ends when the server stops
	cancel context.CancelFunc
	done   chan error
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// censusCatalogNow keeps the catalogue on the route fixture's timeline.
// synctest starts at midnight UTC on January 1, 2000, which would rewind
// the airing cursor into the fixture's already-aired history. Keep the
// bubble's elapsed time so future airings still come due, including after
// a second server start in the same bubble.
func censusCatalogNow() time.Time {
	bubbleStart := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	return perfGateNow().Add(time.Since(bubbleStart))
}

// startIdleServer boots the server in dir as Serve does, inside the
// calling bubble: New, then Run behind its front door. Only the network is
// in memory (bubbleNet); nothing reaches the internet.
func startIdleServer(t *testing.T, dir string, owner perfharness.Viewer) *idleServer {
	t.Helper()
	return startIdleServerPrepared(t, dir, owner, nil)
}

func startIdleServerPrepared(t *testing.T, dir string, owner perfharness.Viewer, prepare func(*App)) *idleServer {
	t.Helper()
	s := &idleServer{t: t, net: newBubbleNet(), owner: owner, log: &lockedBuffer{}, done: make(chan error, 1)}
	logger := slog.New(slog.NewTextHandler(s.log, &slog.HandlerOptions{Level: slog.LevelWarn}))
	s.front = newFrontDoor(startup.NewTracker("census", nil), logger)
	ln, err := s.net.Listen("tcp", "127.0.0.1:32400")
	if err != nil {
		t.Fatal(err)
	}
	s.front.serve(ln)
	a, err := New(t.Context(), Options{
		DataDir: dir, Logger: logger, front: s.front,
		CatalogNow:          censusCatalogNow,
		plextvHTTP:          &http.Client{Transport: perfMatrixPlexTV{}},
		diskUsage:           func() (int64, int64, error) { return 1 << 40, 1 << 39, nil },
		fixtureListen:       s.net.Listen,
		fixtureDial:         s.net.Dial,
		fixtureListenPacket: s.net.ListenPacket,
		fixtureFakeClock:    true,
	})
	if err != nil {
		s.front.close()
		t.Fatal(err)
	}
	if prepare != nil {
		prepare(a)
	}
	s.a = a
	s.ctx, s.cancel = context.WithCancel(t.Context())
	go func() { s.done <- a.Run(s.ctx) }()
	return s
}

func (s *idleServer) stop() {
	s.cancel()
	if err := <-s.done; err != nil {
		s.t.Errorf("Run: %v", err)
	}
	s.a.Close()
	s.front.close()
	if s.t.Failed() {
		s.t.Logf("server log (warnings):\n%s", s.log.String())
	}
}

// idle advances the fake clock by d in one-minute steps, the server alone.
func (s *idleServer) idle(d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end); {
		time.Sleep(min(time.Minute, time.Until(end)))
	}
	synctest.Wait()
}

// get requests path from the server as a viewer's Plex app would.
func (s *idleServer) get(path string) (int, []byte, error) {
	client := &http.Client{Timeout: time.Minute, Transport: &http.Transport{DialContext: s.net.Dial, DisableKeepAlives: true}}
	defer client.CloseIdleConnections()
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:32400"+path, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Token", s.owner.PlexToken)
	req.Header.Set("X-Plex-Client-Identifier", "db-census-viewer")
	req.Header.Set("X-Plex-Product", "Plex for Apple TV")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, body, err
}

// idleCensus is one run's result.
type idleCensus struct {
	backend, scale string
	window         time.Duration
	origins        []store.CensusOrigin
	// startUp is what the server did from New to the end of settle, the
	// online upgrade and every start-up write included. It is reported,
	// not judged: start-up writes have no reviewed allowances yet.
	startUp []store.CensusOrigin
	settle  time.Duration
}

func (c idleCensus) hours() float64 { return c.window.Hours() }

// runIdleCensus boots the server on a copy of the fixture at scale, lets it
// settle, and counts what it does to the database while nobody asks. during,
// if set, runs as the count begins.
func runIdleCensus(t *testing.T, backend string, scale censusScale, settle, window time.Duration, during func(t *testing.T, s *idleServer)) idleCensus {
	t.Helper()
	dir := t.TempDir()
	owner := prepareCensusDataDir(t, dir, backend, scale, nil)
	withoutInternet(t)
	result := idleCensus{backend: backend, scale: scale.name, window: window, settle: settle}
	synctest.Test(t, func(t *testing.T) {
		census := store.StartCensus()
		defer census.Stop()
		s := startIdleServer(t, dir, owner)
		defer s.stop()
		s.idle(settle)
		result.startUp = census.Origins()
		census.Reset()
		if during != nil {
			during(t, s)
		}
		started := time.Now()
		s.idle(window)
		result.window = time.Since(started)
		census.Stop()
		result.origins = census.Origins()
	})
	return result
}

func TestSecondStartDatabaseCensus(t *testing.T) {
	backend := censusBackend(t)
	settle := censusMinutes(t, dbCensusSettleEnv, 10)
	for _, scale := range censusScales {
		t.Run(scale.name, func(t *testing.T) {
			dir := t.TempDir()
			owner := prepareCensusDataDir(t, dir, backend, scale, nil)
			withoutInternet(t)
			synctest.Test(t, func(t *testing.T) {
				first := startIdleServer(t, dir, owner)
				first.idle(settle)
				first.stop()
				census := store.StartCensus()
				defer census.Stop()
				second := startIdleServer(t, dir, owner)
				defer second.stop()
				second.idle(settle)
				census.Stop()
				var writes int64
				for _, origin := range census.Origins() {
					for _, statement := range origin.SQL {
						if store.MutatesSQL(statement.SQL, backend == "postgres") && !secondStartProcessWrite(statement.SQL) {
							writes += statement.Count
							t.Logf("%s issued %d × %s (%s)", origin.Origin, statement.Count, statement.SQL, statement.Site)
						}
					}
				}
				if writes != 0 {
					t.Fatalf("%s %s second start issued %d extra writes", backend, scale.name, writes)
				}
				t.Logf("%s %s second start issued no extra writes", backend, scale.name)
			})
		})
	}
}

// These operations belong to opening a fresh process. Each process gets a
// new payload owner and a device ID range that survives a crash. The schema
// probe's IF NOT EXISTS leaves an already-present table intact.
func secondStartProcessWrite(query string) bool {
	return strings.HasPrefix(query, "CREATE TABLE IF NOT EXISTS schema_migrations ") ||
		strings.HasPrefix(query, "DELETE FROM playback_payload_incarnations WHERE domain=? AND incarnation=?") ||
		strings.HasPrefix(query, "INSERT INTO playback_payload_incarnations(domain,incarnation,witness_slot)") ||
		strings.HasPrefix(query, "UPDATE stats_device_registry_counter SET next_id=MAX(next_id,")
}

// TestIdleDatabaseCensus measures idle writes, transactions and attributed
// reads at two catalogue sizes, and checks writer priority.
func TestIdleDatabaseCensus(t *testing.T) {
	backend := censusBackend(t)
	settle := censusMinutes(t, dbCensusSettleEnv, 10)
	window := censusMinutes(t, dbCensusWindowEnv, 60)
	var results []idleCensus
	for _, scale := range censusScales {
		ok := t.Run(scale.name, func(t *testing.T) {
			results = append(results, runIdleCensus(t, backend, scale, settle, window, nil))
		})
		if !ok {
			return
		}
	}
	var report bytes.Buffer
	for _, r := range results {
		writeCensusTable(&report, r)
	}
	for _, r := range results {
		writeCensusTable(&report, idleCensus{backend: r.backend, scale: r.scale + " start-up (reported, not judged)", window: r.settle, origins: r.startUp})
	}
	findings := idleCensusFindings(os.Getenv(perfCIReleaseGateEnv) == "1", results)
	writeCensusFindings(&report, findings)
	t.Log("\n" + report.String())
	if path := os.Getenv(dbCensusReportEnv); path != "" {
		if err := os.WriteFile(path, report.Bytes(), 0o600); err != nil {
			t.Error(err)
		}
	}
	for _, f := range findings.failures {
		t.Error(f)
	}
}

type censusFindings struct {
	reportWork            bool
	failures, diagnostics []string
}

func (f *censusFindings) countWork(reasons ...string) {
	if f.reportWork {
		f.diagnostics = append(f.diagnostics, reasons...)
	} else {
		f.failures = append(f.failures, reasons...)
	}
}

func idleCensusFindings(reportWork bool, results []idleCensus) censusFindings {
	findings := censusFindings{reportWork: reportWork}
	for _, result := range results {
		checkIdleCensus(&findings, result)
	}
	if len(results) == len(censusScales) {
		findings.countWork(censusScaleFailures(results[0], results[1])...)
	}
	return findings
}

// checkIdleCensus keeps writer-priority failures independent of idle budgets.
func checkIdleCensus(findings *censusFindings, c idleCensus) {
	at := c.backend + " " + c.scale
	for _, o := range c.origins {
		if o.Statements == 0 && o.Transactions() == 0 && o.ForegroundTurns+o.BackgroundTurns+o.IndexBuildTurns == 0 &&
			o.QueuedBehindIndexBuild+o.PassedOverIndexBuild+o.BackgroundBehindIndexBuild+o.RequestBackgroundTurns == 0 {
			continue
		}
		if f := censusRequestBackgroundFailure(at, o); f != "" {
			findings.failures = append(findings.failures, f)
		}
		if o.Unattributed {
			findings.countWork(fmt.Sprintf("%s: %d statements at idle from work that names no origin: %s (name the loop with perftrace.WithOrigin where it starts)%s",
				at, o.Statements, o.Origin, censusTopSQL(o)))
		} else {
			findings.countWork(censusAllowanceFailures(at, o, c.window)...)
		}
		if o.ForegroundTurns > 0 && !strings.HasPrefix(o.Origin, "http") {
			findings.failures = append(findings.failures, fmt.Sprintf("%s: origin %q took %d foreground writer turns: background work queues as a client and goes ahead of online upgrade work", at, o.Origin, o.ForegroundTurns))
		}
		if o.QueuedBehindIndexBuild+o.PassedOverIndexBuild > 0 {
			findings.failures = append(findings.failures, fmt.Sprintf("%s: origin %q queued %d times behind an online index build and took the turn ahead of one %d times", at, o.Origin, o.QueuedBehindIndexBuild, o.PassedOverIndexBuild))
		}
	}
}

// censusAllowanceFailures fails background work that begins transactions,
// writes or takes writer turns beyond its allowance over window: none
// without an entry in idleCensusAllowlist.
func censusAllowanceFailures(at string, o store.CensusOrigin, window time.Duration) []string {
	allow, _ := censusAllowanceFor(o.Origin)
	var failures []string
	check := func(what string, got, perHour int64) {
		bound := int64(float64(perHour) * window.Hours())
		if got > bound {
			failures = append(failures, fmt.Sprintf("%s: origin %q: %d %s in %s idle (allowed %d)%s", at, o.Origin, got, what, window, bound, censusTopSQL(o)))
		}
	}
	check("transactions begun", o.Transactions(), allow.transactions)
	check("write statements", o.Writes, allow.writes)
	check("SQLite writer turns", o.ForegroundTurns+o.BackgroundTurns+o.IndexBuildTurns, allow.turns)
	return failures
}

// censusScaleFailures fails an origin whose idle reads grow with the
// library: more statements, or many more rows, at 10x than at 1x.
func censusScaleFailures(small, large idleCensus) []string {
	byOrigin := func(c idleCensus) map[string]store.CensusOrigin {
		out := map[string]store.CensusOrigin{}
		for _, o := range c.origins {
			out[o.Origin] = o
		}
		return out
	}
	s, l := byOrigin(small), byOrigin(large)
	var failures []string
	for origin, lo := range l {
		so := s[origin]
		// Per hour of idle time, so windows of different length compare.
		sr, lr := perHour(so.Statements, small.hours()), perHour(lo.Statements, large.hours())
		srows, lrows := perHour(so.Rows, small.hours()), perHour(lo.Rows, large.hours())
		// One tick more or less is the start-up's phase, not the library.
		if lr > sr+max(2, sr/10) {
			failures = append(failures, fmt.Sprintf("%s: origin %q runs %d statements an hour at idle at 10x and %d at 1x: its idle work grows with the library%s", large.backend, origin, lr, sr, censusTopSQL(lo)))
		}
		if lrows > 2*srows+100 {
			failures = append(failures, fmt.Sprintf("%s: origin %q reads %d rows an hour at idle at 10x and %d at 1x: its idle reads grow with the library%s", large.backend, origin, lrows, srows, censusTopSQL(lo)))
		}
	}
	slices.Sort(failures)
	return failures
}

func perHour(n int64, hours float64) int64 {
	if hours <= 0 {
		return n
	}
	return int64(float64(n)/hours + 0.5)
}

// censusTopSQL lists an origin's three most frequent statements, and every
// statement that writes or begins a transaction.
func censusTopSQL(o store.CensusOrigin) string {
	var b strings.Builder
	for i, st := range o.SQL {
		if i >= 3 && !censusWriteSQL(st.SQL) {
			continue
		}
		fmt.Fprintf(&b, "\n    %d× %s\n      at %s", st.Count, textclipSQL(st.SQL), st.Site)
	}
	return b.String()
}

func censusWriteSQL(sql string) bool {
	verb, _, _ := strings.Cut(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(sql), "WITH")), " ")
	switch strings.ToUpper(verb) {
	case "INSERT", "UPDATE", "DELETE", "REPLACE", "BEGIN":
		return true
	}
	return strings.Contains(strings.ToUpper(sql), " DELETE FROM ") || strings.Contains(strings.ToUpper(sql), " UPDATE ")
}

func textclipSQL(sql string) string {
	if len(sql) > 160 {
		return sql[:157] + "..."
	}
	return sql
}

// writeCensusTable prints one census: every origin that touched the
// database, its work over the window, and its statements per minute.
func writeCensusTable(w *bytes.Buffer, c idleCensus) {
	fmt.Fprintf(w, "\n### Database census: %s %s, %s\n\n", c.backend, c.scale, c.window)
	fmt.Fprintln(w, "| Origin | Statements | /min | Reads | Writes | Read tx | Write tx | Rows | Writer turns fg/bg/build | Top statement |")
	fmt.Fprintln(w, "|---|---:|---:|---:|---:|---:|---:|---:|---|---|")
	minutes := c.window.Minutes()
	var total store.CensusCounts
	for _, o := range c.origins {
		top := ""
		if len(o.SQL) > 0 {
			top = strings.ReplaceAll(textclipSQL(o.SQL[0].SQL), "|", "\\|")
		}
		rate := 0.0
		if minutes > 0 {
			rate = float64(o.Statements) / minutes
		}
		// A reviewed exception says why it may work at idle.
		origin := o.Origin
		if allow, ok := censusAllowanceFor(o.Origin); ok {
			origin += " (allowed: " + allow.reason + ")"
		}
		fmt.Fprintf(w, "| %s | %d | %.2f | %d | %d | %d | %d | %d | %d/%d/%d | %s |\n", strings.ReplaceAll(origin, "|", "\\|"),
			o.Statements, rate, o.Reads, o.Writes, o.ReadTxns, o.WriteTxns, o.Rows, o.ForegroundTurns, o.BackgroundTurns, o.IndexBuildTurns, top)
		total.Statements += o.Statements
		total.Writes += o.Writes
		total.ReadTxns += o.ReadTxns
		total.WriteTxns += o.WriteTxns
		total.Rows += o.Rows
	}
	if len(c.origins) == 0 {
		fmt.Fprintln(w, "| (nothing) | 0 | 0 | 0 | 0 | 0 | 0 | 0 | 0/0/0 | |")
	}
	fmt.Fprintf(w, "\nTotal: %d statements, %d writes, %d read and %d write transactions, %d rows.\n", total.Statements, total.Writes, total.ReadTxns, total.WriteTxns, total.Rows)
	fmt.Fprintln(w, "\nWhere each origin's most frequent statements come from:")
	for _, o := range c.origins {
		if len(o.SQL) > 0 {
			fmt.Fprintf(w, "- %s:%s\n", o.Origin, censusTopSQL(o))
		}
	}
}

// censusRequestBackgroundFailure fails a background writer turn that a
// request waits on. The upgrade gate counts only client writers behind an
// index build; a client write marked background would slip past it.
func censusRequestBackgroundFailure(at string, o store.CensusOrigin) string {
	if o.RequestBackgroundTurns == 0 {
		return ""
	}
	return fmt.Sprintf("%s: origin %q took %d background writer turns for writes a request waits on: a client's write must not be marked background%s",
		at, o.Origin, o.RequestBackgroundTurns, censusTopSQL(o))
}

func writeCensusFailures(w *bytes.Buffer, failures []string) {
	if len(failures) == 0 {
		fmt.Fprintln(w, "\nThe idle census passes.")
		return
	}
	fmt.Fprintf(w, "\n%d census failures:\n", len(failures))
	for _, f := range failures {
		fmt.Fprintln(w, "- "+f)
	}
}

func writeCensusFindings(w *bytes.Buffer, findings censusFindings) {
	fmt.Fprintf(w, "\nCensus verdicts: %d blocking, %d report-only.\n", len(findings.failures), len(findings.diagnostics))
	if len(findings.failures) != 0 {
		writeCensusFailures(w, findings.failures)
	}
	if len(findings.diagnostics) != 0 {
		fmt.Fprintln(w, "\nReport-only census diagnostics:")
		for _, f := range findings.diagnostics {
			fmt.Fprintln(w, "- "+f)
		}
	}
}
