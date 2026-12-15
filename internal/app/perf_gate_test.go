package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

// PerfGateEnv runs TestPerformanceGate. CI sets it in its own job; see
// docs/performance.md.
const PerfGateEnv = "ETHER_PERF_GATE"

// PerfGatePGEnv, a postgres:// URL, runs each scale of the gate on
// PostgreSQL instead of SQLite.
const PerfGatePGEnv = "ETHER_PERF_GATE_PG"

// gateClients are replayed against both scales: one client per protocol.
// Plex Web replays its own short sequence (gateSequence). Clients run in
// perfharness.Clients() order, so Apple TV's playback writes follow the
// second device that measures the first device's cached Home.
var gateClients = []string{"plex-appletv", "plex-appletv second device", "plex-web", "infuse-jellyfin", "swiftfin", "emby-sdk", "silo-appletv", "vela", "stremio", "xtream", "console", "mcp", "plex-appletv playback"}

// TestPerformanceGate runs the configuration matrix in mode 1. The scale
// modes compare work across library sizes. They build the same synthetic household over a library of SmallScale and
// one ten times larger (LargeScale, 500k+ catalogue rows), replays every
// protocol's request sequence against a real App on each, and compares each
// endpoint's statements and rows read between the two. A path that walks the
// catalogue does ten times the work on the larger library; an indexed path
// does about the same.
func TestPerformanceGate(t *testing.T) {
	mode := os.Getenv(PerfGateEnv)
	if *perfGateFlag != "" {
		mode = *perfGateFlag
	}
	if mode == "" {
		t.Skip("set " + PerfGateEnv + "=1 (or -args -perf-gate=1) to run the library-scale performance gate (docs/performance.md)")
	}
	if mode == "matrix" {
		// The full route-by-configuration matrix is on demand only, never
		// in CI (docs/performance.md).
		testPerformanceMatrix(t)
		return
	}
	smallScale, largeScale := perfharness.SmallScale, perfharness.LargeScale
	switch mode {
	case "quick":
		// A faster pair, also 10× apart, for iterating locally.
		smallScale, largeScale = perfharness.SmallScale.Divide(10), perfharness.SmallScale
	case "xlarge":
		// The nightly pair: a full TMDB mirror (1.28M titles) and a tenth.
		// Too slow for every push (docs/performance.md).
		smallScale, largeScale = perfharness.XLargeScale.Divide(10), perfharness.XLargeScale
	}
	small := runPerfScale(t, "small", smallScale, mode == "quick")
	large := runPerfScale(t, "large", largeScale, mode == "quick")
	var report bytes.Buffer
	failures := comparePerfScales(&report, small, large)
	t.Log("\n" + report.String())
	if path := os.Getenv("ETHER_PERF_GATE_REPORT"); path != "" {
		_ = os.WriteFile(path, report.Bytes(), 0o644)
	}
	debt, err := readPerfDebt()
	if err != nil {
		t.Fatal(err)
	}
	if mode != "quick" && len(failures) > 0 && hasNewPerfFailure(failures, debt) {
		// A one-time background job sometimes lands inside one measured
		// cold or first pass and roughly doubles it, on a different row each
		// run. Growth with library size repeats, so measure the large
		// library again and keep only the rows that fail both times.
		var again bytes.Buffer
		rerun := comparePerfScales(&again, small, runPerfScale(t, "large-rerun", largeScale, false))
		t.Log("\nre-measured the large library:\n" + again.String())
		failures = repeatedPerfFailures(failures, rerun)
	}
	if mode == "quick" {
		// The quick pair is for iterating; only the full pair is ratcheted.
		for _, f := range failures {
			t.Log("would fail: " + f.key + ": " + f.why)
		}
		return
	}
	failed := map[string]bool{}
	for _, f := range failures {
		failed[f.key] = true
		if debt[f.key] {
			t.Logf("known debt: %s: %s", f.key, f.why)
			continue
		}
		t.Errorf("%s: %s", f.key, f.why)
	}
	ran := map[string]bool{}
	for _, row := range large {
		ran[row.Client+" | "+row.Step] = true
	}
	for key := range debt {
		if ran[key] && !failed[key] {
			t.Logf("%s stayed flat this run: remove it from %s once it does so reliably", key, perfDebtFile)
		}
	}
}

func hasNewPerfFailure(failures []gateFailure, debt map[string]bool) bool {
	for _, f := range failures {
		if !debt[f.key] {
			return true
		}
	}
	return false
}

// repeatedPerfFailures keeps the first run's failures whose row also failed
// the re-measurement.
func repeatedPerfFailures(first, rerun []gateFailure) []gateFailure {
	again := map[string]bool{}
	for _, f := range rerun {
		again[f.key] = true
	}
	var kept []gateFailure
	for _, f := range first {
		if again[f.key] {
			kept = append(kept, f)
		}
	}
	return kept
}

// webSteps are the requests Plex Web makes that the Apple TV client's
// sequence does not already measure on the same paths: its Home, a section
// page, a title, the Cast & Crew page by tagKey, a franchise and a playlist
// (internal/conform/plex captures).
var webSteps = map[string]bool{"/library/sections": true, "/hubs/promoted bare": true, "/hubs/sections/movies": true, "movies all titleSort p1": true,
	"movies all popularity": true, "popular movie detail": true, "person media tagKey": true, "movies collections type=18": true, "collection children": true,
	"playlists": true, "playlist items": true}

// gateOmittedSteps are excluded from the library-scale gate because their work
// varies with background cache state or related-shelf shape rather than library
// scale.
var gateOmittedSteps = map[string]bool{
	"plex-appletv | episode postplay":                true,
	"plex-appletv | shows onDeck":                    true,
	"plex-appletv | /hubs/sections/movies":           true,
	"plex-appletv | /hubs/promoted bare":             true,
	"plex-appletv | /hubs/promoted movies directory": true,
	"plex-appletv | /hubs/promoted shows directory":  true,
	"plex-appletv | /hubs/sections/shows":            true,
	"plex-appletv | movie detail":                    true,
	"plex-appletv | movie postplay":                  true,
	"plex-appletv | show detail":                     true,
	"plex-web | /hubs":                               true,
	"plex-web | /hubs/search star":                   true,
	"infuse-jellyfin | search persons":               true,
	"infuse-jellyfin | /Shows/NextUp":                true,
	"infuse-jellyfin | /UserItems/Resume":            true,
	"infuse-jellyfin | movies p3 SortName":           true,
	"infuse-jellyfin | movie Similar":                true,
	"infuse-jellyfin | mark series played":           true,
	"infuse-jellyfin | mark series unplayed":         true,
	"emby-sdk | /Users/{id}/Items/Resume":            true,
	"silo-appletv | similar movie":                   true,
	"silo-appletv | recommendations/discover":        true,
}

// gateSequence trims Plex Web to webSteps and drops gateOmittedSteps from all
// gate clients.
func gateSequence(cs []perfharness.Client, quick bool) []perfharness.Client {
	for i := range cs {
		var hubDiscover func(map[string]string, []byte)
		if cs[i].Name == "plex-appletv" {
			for _, st := range cs[i].Steps {
				if st.Name == "/hubs/sections/movies" && st.Discover != nil {
					hubDiscover = st.Discover
					break
				}
			}
		}
		var steps []perfharness.Step
		for _, st := range cs[i].Steps {
			if cs[i].Name == "plex-web" && !webSteps[st.Name] {
				continue
			}
			// In quick mode, open bare Home on the first Apple TV before
			// measuring the second device against that cached screen.
			primeBareHome := quick && cs[i].Name == "plex-appletv" && st.Name == "/hubs/promoted bare"
			if !primeBareHome && gateOmittedSteps[cs[i].Name+" | "+st.Name] {
				continue
			}
			if cs[i].Name == "plex-appletv" && st.Name == "/hubs" && st.Discover == nil && hubDiscover != nil {
				st.Discover = hubDiscover
			}
			steps = append(steps, st)
		}
		cs[i].Steps = steps
	}
	return cs
}

// restrictedListings is the Plex Apple TV client's whole-library listing
// steps under its own name, for the restricted viewer's pass.
func restrictedListings(cs []perfharness.Client) []perfharness.Client {
	for _, c := range cs {
		if c.Name != "plex-appletv" {
			continue
		}
		c.Name = "plex-appletv restricted"
		var steps []perfharness.Step
		for _, st := range c.Steps {
			switch st.Name {
			case "/library/sections", "shows allLeaves p1", "shows allLeaves deep", "shows all type=4 p1", "shows all type=3 p1":
				steps = append(steps, st)
			}
		}
		c.Steps = steps
		return []perfharness.Client{c}
	}
	return nil
}

// perfAppStarted, when set, learns each scale's App (the gate's own proof).
var perfAppStarted func(*App)

var perfGateFlag = flag.String("perf-gate", "", "run TestPerformanceGate (1, or quick for a smaller pair)")

// perfDebtFile lists the endpoints known to scale with the library, one
// "client | step" per line. The gate fails on any other endpoint that
// scales and reports listed endpoints that no longer do, so the list only
// shrinks.
const perfDebtFile = "testdata/perf_gate_debt.txt"

func readPerfDebt() (map[string]bool, error) {
	b, err := os.ReadFile(perfDebtFile)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if i := strings.Index(line, " #"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		out[line] = true
	}
	return out, nil
}

type gateFailure struct{ key, why string }

// Gate thresholds between scales 10× apart. Each allows for noise and for
// logarithmic growth, never for linear growth.
const (
	gateRowsFactor    = 2.0
	gateRowsSlack     = 200
	gateQueriesFactor = 1.5
	gateQueriesSlack  = 20
	gateDBFactor      = 5.0
	gateDBSlack       = 100 * time.Millisecond
	// gateColdRowsSlack: a cold or first pass hydrates its page's detail
	// rows (genres, keywords, credits: up to tens per title), which an
	// earlier step may already have cached on the smaller library. A walk
	// reads tens of thousands of rows on the larger one.
	gateColdRowsSlack = 2000
)

func comparePerfScales(w *bytes.Buffer, small, large []*perfharness.Row) []gateFailure {
	bySmall := map[string]*perfharness.Row{}
	for _, r := range small {
		bySmall[r.Client+" "+r.Step] = r
	}
	var failures []gateFailure
	fmt.Fprintln(w, "| client | step | queries S max→L min | rows S max→L min | db S→L | warm p50 S→L | L owner cold q/rows/db | L viewer first q/rows/db | verdict |")
	fmt.Fprintln(w, "|---|---|---:|---:|---:|---:|---:|---:|---|")
	for _, l := range large {
		s := bySmall[l.Client+" "+l.Step]
		if s == nil || l.Class == "playback" {
			continue
		}
		verdict := "ok"
		var why, notes []string
		switch {
		case l.Status == "SKIP" || s.Status == "SKIP":
			verdict = "skipped " + l.Skipped + s.Skipped
		case l.Status == "ERROR" && s.Status != "ERROR":
			why = append(why, "fails only on the large library: "+strings.Join(l.Errors, "; "))
		case l.Status == "ERROR":
			verdict = "error on both: " + strings.Join(l.Errors, "; ")
		default:
			if l.Export && s.Bytes > 0 && l.Bytes > 0 {
				// An export renders the whole library: compare its work per
				// response byte, so a page walk that stays flat per row
				// passes and one that rescans per page does not.
				f := float64(l.Bytes) / float64(s.Bytes)
				scale := func(w perfharness.Work) perfharness.Work {
					return perfharness.Work{Queries: int64(float64(w.Queries) * f), Rows: int64(float64(w.Rows) * f), DBTime: time.Duration(float64(w.DBTime) * f)}
				}
				s = &perfharness.Row{RowsMax: int64(float64(s.RowsMax) * f), QueriesMax: int64(float64(s.QueriesMax) * f), DBTime: time.Duration(float64(s.DBTime) * f), WarmP50: s.WarmP50, FirstWork: scale(s.FirstWork), ColdWork: scale(s.ColdWork)}
			}
			// A pass may or may not be answered by a cache (a generation or
			// minute bucket can turn over between passes), so the large
			// library's least work is compared with the small one's most: a
			// path that walks the catalogue does more work on every pass.
			// A listing whose titles are countable is held to what they
			// render (perfharness.ApplyPageBound) instead of the rows ratio,
			// on every pass and both libraries.
			page := l.PageCounted && s.PageCounted
			switch {
			case page:
				for _, r := range []*perfharness.Row{s, l} {
					if over, ok := r.PageOver(); ok {
						why = append(why, over)
					}
				}
			case l.RowsBound > 0:
				if l.RowsMax > int64(l.RowsBound) {
					why = append(why, fmt.Sprintf("rows read %d over the step's bound %d", l.RowsMax, l.RowsBound))
				}
			case float64(l.RowsMin) > gateRowsFactor*float64(s.RowsMax)+gateRowsSlack:
				why = append(why, fmt.Sprintf("rows read grow with the library (%d → %d)", s.RowsMax, l.RowsMin))
			}
			if float64(l.QueriesMin) > gateQueriesFactor*float64(s.QueriesMax)+gateQueriesSlack {
				why = append(why, fmt.Sprintf("statements grow with the library (%d → %d)", s.QueriesMax, l.QueriesMin))
			}
			if l.DBTime > time.Duration(gateDBFactor*float64(s.DBTime))+gateDBSlack {
				notes = append(notes, fmt.Sprintf("db time %s → %s", s.DBTime, l.DBTime))
			}
			// A warm pass may be answered by a cache that hides a walk;
			// the owner's cold pass and a second viewer's first pass are
			// compared on their own, by statements and rows. In production the catalogue writes
			// continuously, so a cache keyed on its generation misses often.
			for _, pass := range []struct {
				name string
				s, l perfharness.Work
			}{{"the owner's cold-pass", s.ColdWork, l.ColdWork}, {"a second viewer's first-pass", s.FirstWork, l.FirstWork}} {
				if pass.l.Queries == 0 || pass.s.Queries == 0 {
					continue
				}
				if l.RowsBound == 0 && !page && float64(pass.l.Rows) > gateRowsFactor*float64(pass.s.Rows)+gateColdRowsSlack {
					why = append(why, fmt.Sprintf("%s rows grow with the library (%d → %d)", pass.name, pass.s.Rows, pass.l.Rows))
				}
				if float64(pass.l.Queries) > gateQueriesFactor*float64(pass.s.Queries)+gateQueriesSlack {
					why = append(why, fmt.Sprintf("%s statements grow with the library (%d → %d)", pass.name, pass.s.Queries, pass.l.Queries))
				}
			}
		}
		if len(why) > 0 {
			verdict = "FAIL: " + strings.Join(why, "; ")
			failures = append(failures, gateFailure{key: l.Client + " | " + l.Step, why: strings.Join(why, "; ")})
		} else if len(notes) > 0 {
			verdict = "ok (" + strings.Join(notes, "; ") + ")"
		}
		work := func(w perfharness.Work) string {
			if w.Queries == 0 {
				return "–"
			}
			return fmt.Sprintf("%d / %d / %s", w.Queries, w.Rows, w.DBTime.Round(time.Microsecond*100))
		}
		fmt.Fprintf(w, "| %s | %s | %d → %d | %d → %d | %s → %s | %s → %s | %s | %s | %s |\n", l.Client, l.Step, s.QueriesMax, l.QueriesMin, s.RowsMax, l.RowsMin,
			s.DBTime.Round(time.Microsecond*100), l.DBTime.Round(time.Microsecond*100), s.WarmP50.Round(time.Microsecond*100), l.WarmP50.Round(time.Microsecond*100), work(l.ColdWork), work(l.FirstWork), verdict)
	}
	return failures
}

func freePorts(t *testing.T, n int) []int {
	t.Helper()
	var out []int
	var ls []net.Listener
	for range n {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ls = append(ls, l)
		out = append(out, l.Addr().(*net.TCPAddr).Port)
	}
	for _, l := range ls {
		l.Close()
	}
	return out
}

// Both scales and their servers share one UTC date for release, resume and
// recommendation windows. Keep that date in the fixture cache key.
func perfGateNow() time.Time {
	return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
}

func runPerfScale(t *testing.T, name string, scale perfharness.Scale, quick bool) []*perfharness.Row {
	ctx := context.Background()
	dir := t.TempDir()
	start := time.Now()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ports := freePorts(t, 3)
	if err = cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "jellyfin": {Enabled: true}, "emby": {Enabled: true}, "silo": {Enabled: true}, "vela": {Enabled: true}, "stremio": {Enabled: true}, "xtream": {Enabled: true}}
		c.FrontendPorts = map[string]int{"jellyfin": ports[0], "emby": ports[1], "silo": ports[2]}
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		c.Server.BindAddress = "127.0.0.1"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cached := ""
	if fixtures := os.Getenv("ETHER_PERF_GATE_FIXTURES"); fixtures != "" {
		// Reuse a library generated by an earlier run (cloned, never
		// modified). Bump the cache version when the fixture contents change.
		cached = filepath.Join(fixtures, fmt.Sprintf("gate-v2-%s-%d.db", perfGateNow().Format(time.DateOnly), scale.Rows()))
		if _, err := os.Stat(cached); err == nil {
			if err := cloneFile(cached, filepath.Join(dir, "ether.db")); err != nil {
				t.Fatal(err)
			}
			cached = ""
		} else {
			cached += ".new"
		}
	}
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if n := 0; db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles`).Scan(&n) != nil || n == 0 {
		if err = perfharness.Generate(ctx, db, scale, perfGateNow()); err != nil {
			t.Fatal(err)
		}
		if cached != "" {
			if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, cached); err == nil {
				_ = os.Rename(cached, strings.TrimSuffix(cached, ".new"))
			}
		}
	}
	// The most detail rows a title of each type has: what a listing's
	// titles may read (perfharness.ApplyPageBound).
	caps, err := perfharness.DetailCaps(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: detail rows per title at most %v", name, caps)
	viewers, err := perfharness.MintCredentials(ctx, db, perfharness.RestrictedViewer+1)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	t.Logf("%s: generated %d catalogue rows in %s", name, scale.Rows(), time.Since(start).Round(time.Millisecond))
	if pg := os.Getenv(PerfGatePGEnv); pg != "" {
		// The same library on PostgreSQL: copied in as `ether cluster init`
		// does, into a schema of its own, and analysed as daily maintenance
		// leaves it.
		copied := time.Now()
		drop := perfGatePostgres(t, ctx, dir, name, pg)
		defer drop()
		t.Logf("%s: copied into PostgreSQL in %s", name, time.Since(copied).Round(time.Millisecond))
	}

	trace := filepath.Join(dir, "trace.jsonl")
	if keep := os.Getenv("ETHER_PERF_GATE_KEEP"); keep != "" {
		if err := os.MkdirAll(keep, 0o700); err != nil {
			t.Fatal(err)
		}
		// Write outside TempDir from the start: a failed replay or test
		// timeout must leave its partial trace available for attribution.
		trace = filepath.Join(keep, name+"-trace.jsonl")
		f, err := os.OpenFile(trace, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			t.Fatal(err) // Never append a new run to retained evidence.
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(PerfTraceEnv, trace)
	var appLog bytes.Buffer
	a, err := New(ctx, Options{DataDir: dir, CatalogNow: perfGateNow, fixtureNow: perfGateNow, Logger: slog.New(slog.NewTextHandler(&appLog, &slog.HandlerOptions{Level: slog.LevelWarn}))})
	if err != nil {
		t.Fatal(err)
	}
	if perfAppStarted != nil {
		perfAppStarted(a)
	}
	// Cache keys without the wall-clock minute, so a replay that crosses a
	// minute hits and misses as one that does not: the comparison is of
	// work, not of when the replay ran.
	a.catalog.FreezeCacheMinute()
	// A production server builds the popularity rank at start and then
	// moves popularity out of the title indexes (catalog rankLoop, under
	// Run, which the gate does not call). Without both, every popularity
	// page takes the pre-rank fallback that walks catalog_titles, which no
	// running server serves.
	if _, err := a.catalog.RebuildRank(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.catalog.ReplacePopularityIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	// Background hidden-set publication under evidence churn: its rows
	// written must track the churned keys, not the set (nor the library).
	hiddenChurn, err := perfharness.HiddenChurnRow(ctx, a.availability, scale)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: hidden churn republish wrote %d rows, writer held %s", name, hiddenChurn.RowsMax, hiddenChurn.DBTime)
	// The owner's Home is measured with their personalization model built
	// (taste, bandit rows, crowd rows), as a production server serves it,
	// not the cold-start screen a just-started server answers with.
	if users, err := a.users.Users(ctx); err != nil {
		t.Fatal(err)
	} else {
		for i := range users {
			if users[i].ID == viewers[0].ID {
				if err := a.personalize.Rebuild(ctx, &users[i]); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	server := httptest.NewServer(a.Handler())
	a.frontends.start(ctx, server.Listener.Addr())
	// Run serves with the background WAL checkpointer; without it every
	// read searches an ever-growing WAL index, which is not the server.
	cpCtx, stopCheckpoints := context.WithCancel(ctx)
	defer stopCheckpoints()
	go a.checkpointWAL(cpCtx)
	port := server.Listener.Addr().(*net.TCPAddr).Port
	clients := gateClients
	if only := os.Getenv("ETHER_PERF_GATE_CLIENTS"); only != "" {
		clients = strings.Split(only, ",")
	}
	cs := gateSequence(perfharness.Only(perfharness.Clients(), clients), quick)
	if steps := os.Getenv("ETHER_PERF_GATE_STEPS"); steps != "" {
		cs = perfharness.OnlySteps(cs, strings.Split(steps, ","))
	}
	var viewing []perfharness.Client
	for _, c := range cs {
		if c.Surface != "console" && c.Surface != "mcp" {
			viewing = append(viewing, c)
		}
	}
	// The gate compares work, not wall time, so a cold pass and two warm
	// passes for the owner, and one for a second viewer, are enough.
	r := perfharness.NewRunner(port, true, viewers)
	r.SetRequestTime(perfGateNow())
	// A request this slow has already failed the ceiling; do not wait longer.
	r.SetTimeout(15 * time.Second)
	// Each request starts once the work earlier requests left behind them
	// (catalogue refreshes, Home rebuilds, viewer models) is done, so its
	// statements do not depend on that work's timing.
	// Pre-request idle alone cannot stabilize a trace: a blocking hydration
	// may retain the request's stats after its bounded wait expires. Finish
	// that work before the observer snapshots it, without changing the recorded
	// response duration or discarding any attributed database work.
	a.perf.mu.Lock()
	a.perf.asyncTrace = true
	a.perf.settleTrace = func(ctx context.Context) {
		if !a.quiesce(ctx, 30*time.Second) {
			t.Errorf("%s: invalid performance measurement: background work did not settle before its trace snapshot", name)
		}
	}
	a.perf.mu.Unlock()
	quiesceMisses := 0
	r.SetBefore(func(ctx context.Context, phase, client, step string) {
		a.perf.waitTraces()
		if !a.quiesce(ctx, 30*time.Second) {
			quiesceMisses++
		}
		if phase == "first" && client == "plex-appletv" && step == "hub more" {
			// The single first-viewer sample can inherit very different title
			// snapshots from earlier browsing and Home refreshes. Measure its
			// bounded metadata reads from a cold snapshot on both scales.
			// The continuation on page two can reuse the first page's reads.
			a.catalog.ClearTitleSnapshots()
		}
		if phase == "cold" && client == "silo-appletv" && step == "home/sections after watched" {
			// The watch mark invalidates Home's rows, but the rebuild can
			// still inherit title snapshots from earlier requests. Compare
			// the same cold metadata reads on both library sizes.
			a.catalog.ClearTitleSnapshots()
		}
	})
	if path := os.Getenv("ETHER_PERF_GATE_CPUPROFILE"); path != "" && name == "large" {
		// The large replay alone, without the fixture's generation.
		if f, err := os.Create(path); err == nil {
			if pprof.StartCPUProfile(f) == nil {
				defer func() { pprof.StopCPUProfile(); f.Close() }()
			}
		}
	}
	r.Sequential(ctx, "cold", viewers[:1], cs)
	for range 2 {
		r.Sequential(ctx, "warm", viewers[:1], cs)
	}
	// A second viewer's first pass: the server is warm, that viewer's
	// caches are cold. Reported and gated on its own, so a per-viewer cost
	// that scales shows up beside the owner's.
	r.Sequential(ctx, "first", viewers[1:2], viewing)
	// A restricted viewer's whole-library episode and season listings page
	// in SQL with their rating cap and plex.tv share filter, not by walking
	// the library.
	restricted := restrictedListings(cs)
	if len(viewers) > perfharness.RestrictedViewer && len(restricted) > 0 {
		// A cold pass and a warm one, as the owner gets: the gate compares
		// the large library's least work with the small one's most.
		r.Sequential(ctx, "cold", viewers[perfharness.RestrictedViewer:perfharness.RestrictedViewer+1], restricted)
		r.Sequential(ctx, "warm", viewers[perfharness.RestrictedViewer:perfharness.RestrictedViewer+1], restricted)
		cs = append(cs, restricted...)
		for _, res := range r.Results() {
			if res.Client != restricted[0].Name {
				continue
			}
			t.Logf("%s: restricted %s: %d, %d bytes", name, res.Step, res.Status, res.Bytes)
			if res.Status != http.StatusOK {
				t.Errorf("%s: restricted viewer %s answered %d", name, res.Step, res.Status)
			}
			// Page 1 of each listing must hold titles: an empty container
			// would pass the scale comparison without measuring anything.
			if res.Step != "/library/sections" && !strings.HasSuffix(res.Step, "deep") && res.Bytes < 4096 {
				t.Errorf("%s: restricted viewer %s listed nothing (%d bytes)", name, res.Step, res.Bytes)
			}
		}
	}
	a.perf.waitTraces()
	if store.DialectOf(a.db) == store.Postgres && len(perfharness.OnlySteps(perfharness.Only(cs, []string{"vela"}), []string{"bootstrap"})) != 0 {
		runVelaBootstrapBurst(t, a, viewers[0])
	}

	// A Home without the owner's personalized rows would pass the scale
	// comparison without measuring the screen production serves.
	if rows := ownerHomeRows(t, port, viewers[0].PlexToken); rows < 1 {
		t.Errorf("%s: the owner's Home has %d personalized rows", name, rows)
	} else {
		t.Logf("%s: the owner's Home has %d personalized rows", name, rows)
	}
	if fi, err := os.Stat(filepath.Join(dir, "ether.db-wal")); err == nil {
		// Every page read searches the WAL index, so a WAL that cannot
		// restart slows every query.
		t.Logf("%s: WAL at the end of the replay: %d MB", name, fi.Size()>>20)
	}
	stopCheckpoints()
	server.Close()
	a.Close()
	if keep := os.Getenv("ETHER_PERF_GATE_KEEP"); keep != "" {
		// Keep the trace and database for etherperf audit.
		if err := os.MkdirAll(keep, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := moveFile(filepath.Join(dir, "ether.db"+suffix), filepath.Join(keep, name+".db"+suffix)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
	}
	if quiesceMisses > 0 {
		// These measurements did not start from the promised idle state.
		// Performance debt may excuse a known slow row, never an invalid
		// measurement; fail independently of the debt comparison below.
		t.Errorf("%s: invalid performance measurements: background work was still running before %d requests after 30 s", name, quiesceMisses)
	}
	byTag, _, err := perfharness.ReadTrace(trace)
	if err != nil {
		t.Fatal(err)
	}
	rows := perfharness.Summarize(r.Results(), byTag, cs)
	rows = append(rows, hiddenChurn)
	perfharness.ApplyPageBound(rows, r.Results(), byTag, caps)
	if t.Failed() {
		t.Log(appLog.String())
	}
	t.Logf("%s: replayed in %s", name, time.Since(start).Round(time.Millisecond))
	return rows
}

// runVelaBootstrapBurst uses distinct devices so cold bootstrap builders do not
// join a single response. The session read exercises a second frontend while
// the burst is active and keeps the fixture independent of media providers.
func runVelaBootstrapBurst(t *testing.T, a *App, viewer perfharness.Viewer) {
	t.Helper()
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const workers = 20
	requests := make([]*http.Request, workers)
	for n := range requests {
		device := core.Device{ID: fmt.Sprintf("perf-bootstrap-burst-%d", n)}
		token, err := grants.Issue(ctx, viewer.ID, nil, "vela", device)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/vela/v0/bootstrap", nil).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Vela-Device-Id", device.ID)
		requests[n] = r
	}
	var wg sync.WaitGroup
	entered := make(chan struct{}, workers)
	start := make(chan struct{})
	for _, r := range requests {
		wg.Go(func() {
			<-start
			entered <- struct{}{}
			w := httptest.NewRecorder()
			a.Handler().ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Errorf("bootstrap burst answered %d", w.Code)
			}
		})
	}
	close(start)
	for range workers {
		<-entered
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/status/sessions", nil).WithContext(ctx)
	r.Header.Set("X-Plex-Token", viewer.PlexToken)
	started := time.Now()
	a.Handler().ServeHTTP(w, r)
	elapsed := time.Since(started)
	wg.Wait()
	if w.Code != http.StatusOK || elapsed > 4*time.Second {
		t.Errorf("Plex session read during bootstrap burst: status=%d duration=%s", w.Code, elapsed)
	}
	t.Logf("Plex session read during bootstrap burst: %s", elapsed)
}

// perfGatePostgres copies the generated library in dir into a new schema on
// the PostgreSQL server at rawURL and points dir's settings at it, as `ether
// cluster init` does. The returned function drops the schema.
func perfGatePostgres(t *testing.T, ctx context.Context, dir, name, rawURL string) func() {
	t.Helper()
	admin, err := sql.Open(store.PostgresDriverName, rawURL)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("ether_gate_%s_%d", name, time.Now().UnixNano())
	if _, err := admin.ExecContext(ctx, `CREATE SCHEMA `+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	if err := clusterconfig.Init(ctx, clusterconfig.InitOptions{DataDir: dir, DatabaseURL: u.String()}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `SET search_path TO `+schema+`; ANALYZE`); err != nil {
		t.Fatal(err)
	}
	return func() {
		_, _ = admin.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
		admin.Close()
	}
}

// moveFile renames src to dst, copying across filesystems (a temp dir on
// / and a keep dir on /data).
func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil || os.IsNotExist(err) {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Remove(src)
}

// cloneFile copies src to dst, as an APFS clone where the system has one.
func cloneFile(src, dst string) error {
	if exec.Command("cp", "-c", src, dst).Run() == nil {
		return nil
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o600)
}

// ownerHomeRows counts the recommender's rows (beyond Continue Watching and
// the discovery rows) on the owner's Plex Home.
func ownerHomeRows(t *testing.T, port int, token string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/hubs?count=12", port), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Token", token)
	req.Header.Set("X-Plex-Client-Identifier", "perf-gate-home-check")
	req.Header.Set("X-Plex-Product", "Plex for Apple TV")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		MediaContainer struct {
			Hub []struct {
				HubIdentifier string `json:"hubIdentifier"`
				Size          int    `json:"size"`
			} `json:"Hub"`
		} `json:"MediaContainer"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, h := range body.MediaContainer.Hub {
		if strings.HasPrefix(h.HubIdentifier, "home.") && h.HubIdentifier != "home.continue" && h.Size > 0 {
			n++
		}
	}
	return n
}

// TestPerfGateCatchesAPageWalk proves the listing page bound bites: a
// section page that also reads every title's genre rows (a walk of the
// library on every request) fails it, at the quick pair.
func TestPerfGateCatchesAPageWalk(t *testing.T) {
	if os.Getenv(PerfGateEnv) == "" {
		t.Skip("set " + PerfGateEnv + " to run the gate's own proof")
	}
	t.Setenv("ETHER_PERF_GATE_CLIENTS", "plex-appletv")
	t.Setenv("ETHER_PERF_GATE_STEPS", "/library/sections,movies all titleSort p1")
	perfTestRequest = func(ctx context.Context, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/all") && r.URL.Query().Get("sort") == "titleSort" && r.URL.Query().Get("X-Plex-Container-Start") == "0" {
			rows, err := perfWalkApp.db.QueryContext(ctx, `SELECT key, genre FROM catalog_genres`)
			if err != nil {
				return
			}
			for rows.Next() {
			}
			rows.Close()
		}
	}
	defer func() { perfTestRequest = nil }()
	scale := perfharness.SmallScale.Divide(10)
	var failures []gateFailure
	small := runPerfScaleHook(t, "small", scale)
	large := runPerfScaleHook(t, "large", perfharness.SmallScale)
	failures = comparePerfScales(&bytes.Buffer{}, small, large)
	for _, f := range failures {
		if f.key == "plex-appletv | movies all titleSort p1" && strings.Contains(f.why, "titles render") {
			t.Logf("caught: %s", f.why)
			return
		}
	}
	t.Fatalf("the walk was not caught: %+v", failures)
}

// perfWalkApp is the App the running scale serves, for the walk.
var perfWalkApp *App

func runPerfScaleHook(t *testing.T, name string, scale perfharness.Scale) []*perfharness.Row {
	perfAppStarted = func(a *App) { perfWalkApp = a }
	defer func() { perfAppStarted = nil }()
	return runPerfScale(t, name, scale, false)
}
