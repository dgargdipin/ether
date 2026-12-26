package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
)

// PerfGateEnv runs TestPerformanceGate. CI sets it in its own job; see
// docs/performance.md.
const PerfGateEnv = "ETHER_PERF_GATE"

// Ordinary CI reports work budgets and gates functional and latency failures.
const perfCIReleaseGateEnv = "ETHER_PERF_CI_RELEASE_GATE"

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
	smallScale, largeScale = smallScale.WithSharedCatalogue(smallScale), largeScale.WithSharedCatalogue(smallScale)
	small := runPerfScale(t, "small", smallScale, mode == "quick")
	var seed *perfScaleSeed
	if mode != "quick" {
		localSQLite := os.Getenv(PerfGatePGEnv) == "" && os.Getenv("ETHER_DEPLOYMENT_FILE") == "" && !(config.Database{}).Effective(os.Getenv).IsPostgres()
		seed = &perfScaleSeed{
			scale:         largeScale,
			preparedShelf: mode == "1" && localSQLite && largeScale.PluginItems > 0,
		}
	}
	large := runPerfScaleWithSeed(t, "large", largeScale, mode == "quick", seed)
	reportWork := os.Getenv(perfCIReleaseGateEnv) == "1"
	var report bytes.Buffer
	failures := comparePerfScalesWithPolicy(&report, small, large, reportWork)
	t.Log("\n" + report.String())
	if path := os.Getenv("ETHER_PERF_GATE_REPORT"); path != "" {
		if err := os.WriteFile(path, report.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	debt, err := readPerfDebt()
	if err != nil {
		t.Fatal(err)
	}
	if reportWork {
		// Scale-work debt cannot exempt a real latency or coverage failure.
		debt = nil
	}
	if mode != "quick" && len(failures) > 0 && hasNewPerfFailure(failures, debt) {
		// A one-time background job sometimes lands inside one measured
		// cold or first pass and roughly doubles it, on a different row each
		// run. Growth with library size repeats, so measure the large
		// library again to confirm growth. Coverage failures on either run
		// stand on their own.
		var again bytes.Buffer
		rerun := comparePerfScalesWithPolicy(&again, small, runPerfScaleWithSeed(t, "large-rerun", largeScale, false, seed), reportWork)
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
		if f.isKnownDebt(debt) {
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
		if !f.isKnownDebt(debt) {
			return true
		}
	}
	return false
}

// repeatedPerfFailures allows a rerun for the existing noisy measurements.
// Cold Home requires a complete, zero-write measured response on each scale.
func repeatedPerfFailures(first, rerun []gateFailure) []gateFailure {
	again := map[string]bool{}
	for _, f := range rerun {
		if !f.coverage {
			again[f.key] = true
		}
	}
	var kept []gateFailure
	seen := map[gateFailure]bool{}
	for _, f := range first {
		if f.strict || again[f.key] {
			kept = append(kept, f)
			seen[f] = true
		}
	}
	for _, f := range rerun {
		if f.coverage && !seen[f] {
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
	"plex-appletv | /hubs/promoted bare":             true,
	"plex-appletv | /hubs/promoted movies directory": true,
	"plex-appletv | /hubs/promoted shows directory":  true,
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
			if !quick && cs[i].Surface == "silo" && st.Name == "catalog movies title letter index" {
				st.Accept = perfharness.AcceptSiloDeepTitleBoundary
			}
			if cs[i].Name == "plex-appletv" && st.Name == "/hubs" && st.Discover == nil && hubDiscover != nil {
				st.Discover = hubDiscover
			}
			steps = append(steps, st)
		}
		if cs[i].Name == "plex-appletv" {
			index := slices.IndexFunc(steps, func(step perfharness.Step) bool { return step.Name == "/hubs cold Home" })
			if index > 0 {
				cold := steps[index]
				copy(steps[1:index+1], steps[:index])
				steps[0] = cold
			}
		}
		cs[i].Steps = steps
	}
	return cs
}

// restrictedListings is the Plex Apple TV client's whole-library listing
// steps, and every client's Home, under the client's own name with
// " restricted", for the restricted viewer's pass. A Home client keeps the
// steps that discover the handles its Home requests need.
func restrictedListings(cs []perfharness.Client) []perfharness.Client {
	var out []perfharness.Client
	for _, c := range cs {
		keep := restrictedSteps[c.Name]
		if keep == nil {
			continue
		}
		last := -1
		for n, st := range c.Steps {
			if keep[st.Name] {
				last = n
			}
		}
		var steps []perfharness.Step
		for n, st := range c.Steps {
			if keep[st.Name] || st.Discover != nil && n < last {
				steps = append(steps, st)
			}
		}
		if len(steps) == 0 {
			continue
		}
		c.Name += " restricted"
		c.Steps = steps
		out = append(out, c)
	}
	return out
}

// restrictedListingSteps are the whole-library listings whose first page
// must hold titles for the restricted viewer.
var restrictedListingSteps = map[string]bool{
	"shows allLeaves p1": true, "shows all type=4 p1": true, "shows all type=3 p1": true,
	"plugin Home cold Home": true, "plugin Recommended cold Home": true, "plugin collection Recommended cold Home": true,
}

// restrictedSteps is what the restricted viewer replays per client: the
// listings above, and every Home request: a rating cap and a share filter
// apply to each row Home builds.
var restrictedSteps = map[string]map[string]bool{
	"plex-appletv": {
		"/library/sections": true, "shows allLeaves deep": true,
		"shows allLeaves p1": true, "shows all type=4 p1": true, "shows all type=3 p1": true,
		"plugin Home cold Home": true, "plugin Recommended cold Home": true, "plugin collection Recommended cold Home": true,
		"/hubs cold Home": true, "/hubs": true, "/hubs/promoted cold Home": true, "/hubs/promoted": true,
		"/hubs/promoted bare cold Home": true, "/hubs/promoted bare": true,
		"/hubs/continueWatching": true, "/library/onDeck": true,
	},
	"vela": {"bootstrap": true, "library shows rows": true},
	"infuse-jellyfin": {
		"/UserViews cold Home": true, "/UserItems/Resume cold Home": true, "/UserItems/Resume": true,
		"/Shows/NextUp cold Home": true, "/Shows/NextUp": true,
		"/Items/Latest movies cold Home": true, "/Items/Latest movies": true,
		"/Items/Latest shows cold Home": true, "/Items/Latest shows": true,
		"/Movies/Recommendations cold Home": true,
	},
	"emby-sdk": {
		"/Users/{id}/Views cold Home": true, "/Users/{id}/Items/Resume cold Home": true, "/Users/{id}/Items/Resume": true,
		"/Shows/NextUp cold Home": true, "/Shows/NextUp": true,
		"/Users/{id}/Items/Latest cold Home": true, "/Users/{id}/Items/Latest": true, "favorites cold Home": true,
	},
	"silo-appletv": {"home/sections": true},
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

type gateFailure struct {
	key, why string
	strict   bool
	coverage bool
}

func (f gateFailure) isKnownDebt(debt map[string]bool) bool {
	return !f.coverage && debt[f.key]
}

// Gate thresholds between scales 10× apart. Each allows for noise and for
// logarithmic growth, never for linear growth.
const (
	gateRowsFactor = 2.0
	gateRowsSlack  = 200
	gateDBFactor   = 5.0
	gateDBSlack    = 100 * time.Millisecond
	// gateColdRowsSlack: a cold or first pass hydrates its page's detail
	// rows (genres, keywords, credits: up to tens per title), which an
	// earlier step may already have cached on the smaller library. A walk
	// reads tens of thousands of rows on the larger one.
	gateColdRowsSlack = 2000
)

func comparePerfScales(w *bytes.Buffer, small, large []*perfharness.Row) []gateFailure {
	return comparePerfScalesWithPolicy(w, small, large, false)
}

func comparePerfScalesWithPolicy(w *bytes.Buffer, small, large []*perfharness.Row, reportWork bool) []gateFailure {
	const (
		statementFactor = 1.5
		statementSlack  = 20
		warmCeiling     = 2 * time.Second
	)
	bySmall := map[[2]string]*perfharness.Row{}
	for _, r := range small {
		bySmall[[2]string{r.Client, r.Step}] = r
	}
	var failures []gateFailure
	var statements bytes.Buffer
	fmt.Fprintln(w, "| client | step | queries S max→L min | rows S max→L min | db S→L | warm p50 S→L | L owner cold q/rows/db | L viewer first q/rows/db | verdict |")
	fmt.Fprintln(w, "|---|---|---:|---:|---:|---:|---:|---:|---|")
	missingCounterpart := func(row *perfharness.Row, missingScale string) {
		if row.Class == "playback" && !row.ColdHome {
			return
		}
		sample := "request sample"
		if row.ColdHome {
			sample = "Home sample"
		}
		why := "missing " + missingScale + "-catalogue " + sample
		if len(row.Errors) > 0 {
			why += "; available request failed: " + strings.Join(row.Errors, "; ")
		}
		failures = append(failures, gateFailure{key: row.Client + " | " + row.Step, why: why, strict: true, coverage: true})
		fmt.Fprintf(w, "| %s | %s | – | – | – | – | – | – | FAIL: %s |\n", row.Client, row.Step, why)
	}
	for _, l := range large {
		key := [2]string{l.Client, l.Step}
		s := bySmall[key]
		delete(bySmall, key)
		if s == nil {
			missingCounterpart(l, "small")
			continue
		}
		if l.Class == "playback" {
			if l.ColdHome {
				missingCounterpart(l, "small")
			}
			continue
		}
		verdict := "ok"
		var why, notes, diagnostics []string
		workIssues := &why
		if reportWork {
			workIssues = &diagnostics
		}
		requiredHub := strings.HasPrefix(l.Step, "plugin ") || l.Step == "/hubs/sections/movies" || l.Step == "/hubs/sections/shows" || l.Step == "/hubs/items/movie.toprated.genre"
		requiredHubPage := l.Client == "plex-appletv" && (l.Step == "hub more" || l.Step == "hub more p2")
		phases := map[string]bool{}
		changedPhases := map[string]bool{}
		observedSmall := s
		compareStatements := func(name, phase string, observed, baseline, measured int64) {
			if float64(measured) > statementFactor*float64(baseline)+statementSlack {
				*workIssues = append(*workIssues, fmt.Sprintf("%s grow with the library (%d → %d)", name, baseline, measured))
				if phase != "warm" {
					phases[phase] = true
				}
			} else if observed != measured {
				notes = append(notes, fmt.Sprintf("%s %d → %d", name, observed, measured))
			}
			if observed != measured {
				changedPhases[phase] = true
				if phase == "warm" {
					// The aggregate also includes cold requests.
					changedPhases["cold"] = true
				}
			}
		}
		coldHome := l.ColdHome || s.ColdHome
		coverage := false
		if coldHome {
			coverage = len(l.Errors)+len(s.Errors) > 0 || l.ColdWork.Samples != 1 || s.ColdWork.Samples != 1 ||
				!hasGatePhase(s, "cold") || !hasGatePhase(l, "cold")
			if coverage {
				why = append(why, "missing successful cold Home sample on one or both scales")
				if len(s.Errors) > 0 {
					why = append(why, "small "+s.Errors[0])
				}
				if len(l.Errors) > 0 {
					why = append(why, "large "+l.Errors[0])
				}
			}
			for _, samples := range [][]perfharness.StatementSample{s.StatementSamples, l.StatementSamples} {
				for _, sample := range samples {
					if sample.Trace.Writes != 0 {
						*workIssues = append(*workIssues, fmt.Sprintf("%s Home wrote %d statements", sample.Phase, sample.Trace.Writes))
						break
					}
				}
			}
		}
		for _, scale := range []struct {
			name string
			row  *perfharness.Row
		}{{"small", s}, {"large", l}} {
			row := scale.row
			switch {
			case row.Status == "ERROR" || len(row.Errors) > 0:
				if !coldHome || len(row.Errors) == 0 {
					detail := scale.name + " library request failed"
					if len(row.Errors) > 0 {
						detail += ": " + strings.Join(row.Errors, "; ")
					}
					why = append(why, detail)
				}
				coverage = true
			case row.Status == "INCOMPLETE":
				why = append(why, scale.name+" library request incomplete")
				coverage = true
			}
		}
		switch {
		case coverage:
			// The coverage failure already accounts for the unavailable work.
		case requiredHubPage && (s.SkipCount > 0 || l.SkipCount > 0):
			why = append(why, fmt.Sprintf("required Movies hub page missing from the replay (small %d skipped: %q, large %d skipped: %q)", s.SkipCount, s.Skipped, l.SkipCount, l.Skipped))
			coverage = true
		case l.Step == "/hubs/items/movie.toprated.genre" && s.Status == "SKIP" && s.Skipped == "missing {movieGenreHub}" && l.Status != "SKIP":
			// The small library's Movies hubs need not rank a Top-Rated genre
			// row into their first page; the large library must.
			verdict = "ok (large only: the small library offered no genre hub)"
		case requiredHub && (l.Status == "SKIP" || s.Status == "SKIP"):
			why = append(why, fmt.Sprintf("required hub fixture did not supply a request (small %q, large %q)", s.Skipped, l.Skipped))
			coverage = true
		case s.Status == "SKIP" && l.Status == "SKIP" && s.Skipped != "" && s.Skipped == l.Skipped:
			// The same explicit prerequisite was unavailable at both scales.
			verdict = "skipped " + s.Skipped
		case l.Status == "SKIP" || s.Status == "SKIP":
			why = append(why, fmt.Sprintf("unmatched request skip (small %q, large %q)", s.Skipped, l.Skipped))
			coverage = true
		default:
			if l.Export && s.Bytes > 0 && l.Bytes > 0 {
				// An export renders the whole library: compare its work per
				// response byte, so a page walk that stays flat per row
				// passes and one that rescans per page does not.
				f := float64(l.Bytes) / float64(s.Bytes)
				scale := func(w perfharness.Work) perfharness.Work {
					w.Queries = int64(float64(w.Queries) * f)
					w.Rows = int64(float64(w.Rows) * f)
					return w
				}
				s = &perfharness.Row{
					RowsMax:    int64(float64(s.RowsMax) * f),
					QueriesMax: int64(float64(s.QueriesMax) * f),
					DBTime:     time.Duration(float64(s.DBTime) * f),
					ColdWork:   scale(s.ColdWork),
					FirstWork:  scale(s.FirstWork),
				}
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
						*workIssues = append(*workIssues, over)
					}
				}
			case l.RowsBound > 0:
				if l.RowsMax > int64(l.RowsBound) {
					*workIssues = append(*workIssues, fmt.Sprintf("rows read %d over the step's bound %d", l.RowsMax, l.RowsBound))
				}
			case float64(l.RowsMin) > gateRowsFactor*float64(s.RowsMax)+gateRowsSlack:
				*workIssues = append(*workIssues, fmt.Sprintf("rows read grow with the library (%d → %d)", s.RowsMax, l.RowsMin))
			}
			compareStatements("statements", "warm", observedSmall.QueriesMax, s.QueriesMax, l.QueriesMin)
			if l.DBTime > time.Duration(gateDBFactor*float64(s.DBTime))+gateDBSlack {
				*workIssues = append(*workIssues, fmt.Sprintf("database time grows with the library (%s → %s)", s.DBTime, l.DBTime))
			}
			if l.WarmP50 > warmCeiling && !l.Export {
				why = append(why, fmt.Sprintf("warm p50 %s over %s", l.WarmP50, warmCeiling))
			}
			// A warm pass may be answered by a cache that hides a walk;
			// the owner's cold pass and a second viewer's first pass are
			// compared on their own, by statements and rows. In production the catalogue writes
			// continuously, so a cache keyed on its generation misses often.
			for _, pass := range []struct {
				name, phase string
				s, l        perfharness.Work
				observed    int64
			}{
				{"the owner's cold-pass", "cold", s.ColdWork, l.ColdWork, observedSmall.ColdWork.Queries},
				{"a second viewer's first-pass", "first", s.FirstWork, l.FirstWork, observedSmall.FirstWork.Queries},
			} {
				if pass.s.Samples == 0 || pass.l.Samples == 0 {
					continue
				}
				if l.RowsBound == 0 && !page && float64(pass.l.Rows) > gateRowsFactor*float64(pass.s.Rows)+gateColdRowsSlack {
					*workIssues = append(*workIssues, fmt.Sprintf("%s rows grow with the library (%d → %d)", pass.name, pass.s.Rows, pass.l.Rows))
					phases[pass.phase] = true
				}
				compareStatements(pass.name+" statements", pass.phase, pass.observed, pass.s.Queries, pass.l.Queries)
			}
		}
		if len(why) > 0 {
			verdict = "FAIL: " + strings.Join(why, "; ")
			failures = append(failures, gateFailure{key: l.Client + " | " + l.Step, why: strings.Join(why, "; "), strict: coldHome || coverage, coverage: coverage})
		}
		if len(diagnostics) > 0 {
			diagnostic := "DIAGNOSTIC: " + strings.Join(diagnostics, "; ")
			if len(why) == 0 {
				verdict = diagnostic
			} else {
				verdict += "; " + diagnostic
			}
		}
		if len(notes) > 0 {
			verdict += " (" + strings.Join(notes, "; ") + ")"
		}
		for _, scale := range []struct {
			name    string
			samples []perfharness.StatementSample
		}{{"small", observedSmall.StatementSamples}, {"large", l.StatementSamples}} {
			for _, sample := range scale.samples {
				if changedPhases[sample.Phase] || (len(why)+len(diagnostics) > 0 && (len(phases) == 0 || phases[sample.Phase])) {
					writeGateStatements(&statements, scale.name, sample)
				}
			}
		}
		work := func(w perfharness.Work) string {
			if w.Samples == 0 {
				return "–"
			}
			return fmt.Sprintf("%d / %d / %s", w.Queries, w.Rows, w.DBTime.Round(time.Microsecond*100))
		}
		fmt.Fprintf(w, "| %s | %s | %d → %d | %d → %d | %s → %s | %s → %s | %s | %s | %s |\n", l.Client, l.Step, observedSmall.QueriesMax, l.QueriesMin, observedSmall.RowsMax, l.RowsMin,
			observedSmall.DBTime.Round(time.Microsecond*100), l.DBTime.Round(time.Microsecond*100), observedSmall.WarmP50.Round(time.Microsecond*100), l.WarmP50.Round(time.Microsecond*100), work(l.ColdWork), work(l.FirstWork), verdict)
	}
	for _, s := range small {
		if bySmall[[2]string{s.Client, s.Step}] != nil {
			missingCounterpart(s, "large")
		}
	}
	w.Write(statements.Bytes())
	return failures
}

func hasGatePhase(row *perfharness.Row, phase string) bool {
	return slices.ContainsFunc(row.StatementSamples, func(sample perfharness.StatementSample) bool {
		return sample.Phase == phase
	})
}

var gateBindList = regexp.MustCompile(`\((?:\?|\$[0-9]+)(?:,\s*(?:\?|\$[0-9]+))*\)`)

func writeGateStatements(w *bytes.Buffer, scale string, sample perfharness.StatementSample) {
	tr := sample.Trace
	fmt.Fprintf(w, "\n%s %s (%s), %d counted statements\n", scale, sample.Phase, tr.Tag, tr.Queries)
	type group struct {
		sql, site string
		count     int64
	}
	bySQL := map[string]group{}
	for _, stmt := range tr.Statements {
		if stmt.Count == 0 {
			continue
		}
		sql := gateBindList.ReplaceAllString(strings.Join(strings.Fields(stmt.SQL), " "), "(?...)")
		g := bySQL[sql]
		g.sql = sql
		if g.site == "" {
			g.site = stmt.Site
		}
		g.count += stmt.Count
		bySQL[sql] = g
	}
	groups := make([]group, 0, len(bySQL))
	var total int64
	for _, g := range bySQL {
		groups = append(groups, g)
		total += g.count
	}
	slices.SortFunc(groups, func(a, b group) int {
		if a.count != b.count {
			if a.count > b.count {
				return -1
			}
			return 1
		}
		return strings.Compare(a.sql, b.sql)
	})
	for _, g := range groups {
		fmt.Fprintf(w, "  %4d × %s [%s]\n", g.count, g.sql, g.site)
	}
	if total != tr.Queries {
		fmt.Fprintf(w, "  SQL breakdown accounts for %d of %d statements\n", total, tr.Queries)
	}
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

type perfRouteReplay func(context.Context, *App, Options, []perfharness.Viewer, string)

func configurePerfScale(t *testing.T, dir string, sweep bool, ports []int) {
	t.Helper()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err = cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "jellyfin": {Enabled: true}, "emby": {Enabled: true}, "silo": {Enabled: true}, "vela": {Enabled: true}, "stremio": {Enabled: true}, "xtream": {Enabled: true}}
		if !sweep {
			c.FrontendPorts = map[string]int{"jellyfin": ports[0], "emby": ports[1], "silo": ports[2]}
		}
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		c.Server.BindAddress = "127.0.0.1"
		if sweep {
			c.Plex.Token, c.Plex.Claimed = "fixture-plex-owner", true
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func generatePerfScale(t *testing.T, ctx context.Context, db *sql.DB, scale perfharness.Scale) {
	t.Helper()
	if err := perfharness.Generate(ctx, db, scale, perfGateNow()); err != nil {
		t.Fatal(err)
	}
}

func seedPerfRouteScale(t *testing.T, ctx context.Context, db *sql.DB, scale perfharness.Scale) {
	t.Helper()
	if err := seedRouteSweep(ctx, db, scale); err != nil {
		t.Fatal(err)
	}
}

func openPerfScaleCatalogue(t *testing.T, ctx context.Context, dir string, scale perfharness.Scale, sweep bool) *sql.DB {
	t.Helper()
	cached := ""
	if fixtures := os.Getenv("ETHER_PERF_GATE_FIXTURES"); fixtures != "" {
		// Reuse a library generated by an earlier run (cloned, never
		// modified). Bump the cache version when the fixture contents change.
		fixtureName := fmt.Sprintf("gate-v9-%s-%d.db", perfGateNow().Format(time.DateOnly), scale.Rows())
		if sweep {
			fixtureName = fmt.Sprintf("route-sweep-v14-%s-%+v.db", perfGateNow().Format(time.DateOnly), scale)
		} else if scale.HasSharedCatalogue() {
			fixtureName = fmt.Sprintf("gate-paired-v8-%s-%+v.db", perfGateNow().Format(time.DateOnly), scale)
		}
		cached = filepath.Join(fixtures, fixtureName)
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
	ready := false
	defer func() {
		if !ready {
			db.Close()
		}
	}()
	if n := 0; db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles`).Scan(&n) != nil || n == 0 {
		generatePerfScale(t, ctx, db, scale)
		if cached != "" {
			if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, cached); err == nil {
				_ = os.Rename(cached, strings.TrimSuffix(cached, ".new"))
			}
		}
	}
	if sweep {
		seedPerfRouteScale(t, ctx, db, scale)
	}
	ready = true
	return db
}

// perfScaleSeed holds the closed, checkpointed SQLite fixture before either
// pass mints credentials or serves any requests. Mode 1 also builds the initial
// plugin shelf cells and their fixed fixture collection here. Neither pass can
// update the seed. Layout, app caches and later policy changes belong to each
// pass, as do settings, keys, playback state changes and traces.
type perfScaleSeed struct {
	scale         perfharness.Scale
	preparedShelf bool
	path          string
}

func (s *perfScaleSeed) openClone(t *testing.T, ctx context.Context, dir, name string) *sql.DB {
	t.Helper()
	if s.path == "" {
		start := time.Now()
		seedDir := t.TempDir()
		db := openPerfScaleCatalogue(t, ctx, seedDir, s.scale, false)
		if s.preparedShelf {
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			preparePerfShelfSeed(t, ctx, seedDir)
			t.Logf("%s: published initial plugin shelves in the clean seed in %s", name, time.Since(started).Round(time.Millisecond))
			var err error
			db, err = store.Open(ctx, seedDir)
			if err != nil {
				t.Fatal(err)
			}
			// The preparation App opened auth but issued no credentials.
			// Each replay App generates its own cast signing key at startup.
			if _, err := db.ExecContext(ctx, `DELETE FROM auth_cast_signing_key`); err != nil {
				db.Close()
				t.Fatal(err)
			}
		}
		checkpointErr := store.CheckpointFull(ctx, db)
		if err := errors.Join(checkpointErr, db.Close()); err != nil {
			t.Fatalf("%s: close clean catalogue seed: %v", name, err)
		}
		s.path = filepath.Join(seedDir, "ether.db")
		t.Logf("%s: prepared clean seed for %d catalogue rows in %s", name, s.scale.Rows(), time.Since(start).Round(time.Millisecond))
	}
	start := time.Now()
	if err := cloneFile(s.path, filepath.Join(dir, "ether.db")); err != nil {
		t.Fatalf("%s: clone clean catalogue seed: %v", name, err)
	}
	t.Logf("%s: cloned clean catalogue seed in %s", name, time.Since(start).Round(time.Millisecond))
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func preparePerfShelfSeed(t *testing.T, ctx context.Context, dir string) {
	t.Helper()
	configurePerfScale(t, dir, false, freePorts(t, 3))
	var appLog bytes.Buffer
	a, err := New(ctx, Options{
		DataDir: dir, CatalogNow: perfGateNow, fixtureNow: perfGateNow,
		Logger:               slog.New(slog.NewTextHandler(&appLog, &slog.HandlerOptions{Level: slog.LevelWarn})),
		fixturePerfTracePath: filepath.Join(dir, "setup-trace.jsonl"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		a.Close()
		if t.Failed() {
			t.Log(appLog.String())
		}
	}()
	viewers, err := perfharness.FixtureViewers(ctx, a.db, perfharness.RestrictedViewer+1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishPerfPluginShelfAdmission(ctx, a, dir, viewers, 1); err != nil {
		t.Fatalf("publish clean seed plugin shelves: %v", err)
	}
	if err := a.waitForIdle(ctx); err != nil {
		t.Fatalf("settle clean seed plugin shelves: %v", err)
	}
}

func seedPerfScale(t *testing.T, ctx context.Context, dir, name string, scale perfharness.Scale, sweep bool, seed *perfScaleSeed) ([]perfharness.Viewer, map[string]int) {
	t.Helper()
	start := time.Now()
	var db *sql.DB
	action := "generated"
	if seed == nil {
		db = openPerfScaleCatalogue(t, ctx, dir, scale, sweep)
	} else {
		if sweep || seed.scale != scale {
			t.Fatalf("%s: clean catalogue seed does not match the replay", name)
		}
		db = seed.openClone(t, ctx, dir, name)
		action = "prepared"
	}
	defer db.Close()
	var caps map[string]int
	if !sweep {
		// The most detail rows a title of each type has: what a listing's
		// titles may read (perfharness.ApplyPageBound).
		var err error
		caps, err = perfharness.DetailCaps(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: detail rows per title at most %v", name, caps)
	}
	viewers, err := perfharness.MintCredentials(ctx, db, perfharness.RestrictedViewer+1)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: %s %d catalogue rows in %s", name, action, scale.Rows(), time.Since(start).Round(time.Millisecond))
	return viewers, caps
}

func TestPerfScaleSeedClonesAreIndependent(t *testing.T) {
	t.Setenv("ETHER_PERF_GATE_FIXTURES", "")
	ctx := t.Context()
	scale := perfharness.SmallScale.Divide(1000)
	scale.HistoryPerViewer, scale.InProgressPerViewer = 12, 4
	seed := &perfScaleSeed{scale: scale}
	firstDir := t.TempDir()
	first, firstCaps := seedPerfScale(t, ctx, firstDir, "first", scale, false, seed)
	seedPath := seed.path
	if len(first) != perfharness.RestrictedViewer+1 {
		t.Fatalf("first clone has %d viewers", len(first))
	}
	db, err := store.Open(ctx, firstDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `UPDATE auth_users SET max_content_rating='NC-17' WHERE id=?`, first[perfharness.RestrictedViewer].ID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	secondDir := t.TempDir()
	second, secondCaps := seedPerfScale(t, ctx, secondDir, "second", scale, false, seed)
	if seedPath == "" || seed.path != seedPath {
		t.Fatal("second clone did not reuse the original seed")
	}
	if len(second) != len(first) || second[0].PlexToken == first[0].PlexToken || !maps.Equal(firstCaps, secondCaps) {
		t.Fatal("second clone must have fresh credentials and the same catalogue detail bounds")
	}
	secondDB, err := store.Open(ctx, secondDir)
	if err != nil {
		t.Fatal(err)
	}
	defer secondDB.Close()
	var rating string
	var tokens int
	err = secondDB.QueryRowContext(ctx, `SELECT max_content_rating, (SELECT COUNT(*) FROM auth_tokens WHERE source='etherperf')
		FROM auth_users WHERE id=?`, second[perfharness.RestrictedViewer].ID).Scan(&rating, &tokens)
	if err != nil || rating != "TV-14" || tokens != len(second) {
		t.Fatalf("second clone inherited first-pass state: rating=%q tokens=%d err=%v", rating, tokens, err)
	}
	if err := perfharness.CheckPluginShelfFixture(ctx, secondDB, scale.PluginItems); err != nil {
		t.Fatal(err)
	}
}

func TestPerfPreparedShelfSeedParity(t *testing.T) {
	t.Setenv("ETHER_PERF_GATE_FIXTURES", "")
	t.Setenv(config.DatabaseURLEnv, "")
	t.Setenv("ETHER_DEPLOYMENT_FILE", "")
	ctx := t.Context()
	scale := perfharness.SmallScale.Divide(1000)
	scale.HistoryPerViewer, scale.InProgressPerViewer = 12, 4
	scale.PluginItems = 125

	// Build the ordinary per-pass fixture as the reference. Compare the
	// actual admitted items for every viewer and view, including the collection.
	controlDir := t.TempDir()
	configurePerfScale(t, controlDir, false, freePorts(t, 3))
	viewers, _ := seedPerfScale(t, ctx, controlDir, "control", scale, false, nil)
	control, err := New(ctx, Options{DataDir: controlDir, CatalogNow: perfGateNow, fixtureNow: perfGateNow, Logger: discardLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	if err := publishPerfPluginShelfFixture(ctx, control, controlDir, viewers, 1); err != nil {
		t.Fatal(err)
	}
	want := perfShelfSeedEntries(t, control.db)
	control.Close()

	seed := &perfScaleSeed{scale: scale, preparedShelf: true}
	var firstKey string
	for _, name := range []string{"first", "repeat"} {
		dir := t.TempDir()
		configurePerfScale(t, dir, false, freePorts(t, 3))
		db := seed.openClone(t, ctx, dir, name)
		defer db.Close()
		var credentials, layouts int
		err := db.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM auth_tokens WHERE source='etherperf') +
			(SELECT COUNT(*) FROM identity_grants) +
			(SELECT COUNT(*) FROM identity_links WHERE provider='local' AND password_hash<>'') +
			(SELECT COUNT(*) FROM auth_cast_signing_key),
			(SELECT COUNT(*) FROM personalize_pages WHERE page='home')`).Scan(&credentials, &layouts)
		if err != nil || credentials != 0 || layouts != 0 {
			t.Fatalf("%s clone inherited replay setup: credentials=%d layouts=%d err=%v", name, credentials, layouts, err)
		}
		if got := perfShelfSeedEntries(t, db); !slices.Equal(got, want) {
			t.Fatalf("%s clone differs from the independently published fixture (%d vs %d admitted items)", name, len(got), len(want))
		}
		if _, err := perfharness.MintCredentials(ctx, db, perfharness.RestrictedViewer+1); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		a, err := New(ctx, Options{DataDir: dir, CatalogNow: perfGateNow, fixtureNow: perfGateNow, Logger: discardLog()})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		if err := mountPerfPreparedShelves(ctx, a, dir); err != nil {
			t.Fatal(err)
		}
		if got := perfShelfSeedEntries(t, a.db); !slices.Equal(got, want) {
			t.Fatalf("%s App mounted a different plugin shelf generation", name)
		}
		key := a.cfg.KeyFingerprint()
		if key == "" || key == firstKey {
			t.Fatalf("%s App did not create a fresh credential key", name)
		}
		firstKey = key
		// Mutate the clone after mounting. The repeat must start with the
		// original cells and no credentials or saved Home layout.
		if _, err := a.db.ExecContext(ctx, `DELETE FROM plugin_shelf_entry`); err != nil {
			t.Fatal(err)
		}
		a.Close()
	}
}

func perfShelfSeedEntries(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `SELECT v.viewer_id, v.view_id, v.library_id, e.item_ref
		FROM plugin_shelf_viewer v
		JOIN plugin_shelf_library l ON l.library_id=v.library_id AND l.built=l.epoch
		JOIN plugin_shelf_cell c ON c.library_id=v.library_id AND c.policy_id=v.policy_id
		JOIN plugin_shelf_entry e ON e.library_id=c.library_id AND e.cell=c.cell_id
		ORDER BY v.viewer_id, v.view_id, e.item_ref`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var entries []string
	var root, collection bool
	for rows.Next() {
		var viewer, view, library int64
		var key string
		if err := rows.Scan(&viewer, &view, &library, &key); err != nil {
			t.Fatal(err)
		}
		root = root || view == library
		collection = collection || view != library
		entries = append(entries, fmt.Sprintf("%d/%d/%s", viewer, view, key))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !root || !collection {
		t.Fatalf("fixture requires completed library and collection shelves: library=%t collection=%t", root, collection)
	}
	return entries
}

func runPerfScale(t *testing.T, name string, scale perfharness.Scale, quick bool, routeReplay ...perfRouteReplay) []*perfharness.Row {
	return runPerfScaleWithSeed(t, name, scale, quick, nil, routeReplay...)
}

func waitPerfPlexLiveHome(t *testing.T, a *App, scale string, fixture perfharness.Viewer) {
	t.Helper()
	ctx := core.WithLiveApp(t.Context(), "plex")
	viewer, err := a.users.ActiveUser(ctx, fixture.ID)
	if err != nil {
		t.Fatalf("%s: load Plex Home fixture viewer %d: %v", scale, fixture.ID, err)
	}
	if err := a.livetv.WaitForAppAvailability(ctx, viewer); err != nil {
		t.Fatalf("%s: prepare Plex Live TV for viewer %d: %v", scale, fixture.ID, err)
	}
}

func runPerfScaleWithSeed(t *testing.T, name string, scale perfharness.Scale, quick bool, seed *perfScaleSeed, routeReplay ...perfRouteReplay) []*perfharness.Row {
	start := time.Now()
	sweep := len(routeReplay) != 0
	ctx := t.Context()
	dir := t.TempDir()
	var ports []int
	if !sweep {
		ports = freePorts(t, 3)
	}
	restoredSweep := sweep && os.Getenv(routeSweepPGFixtureDigestEnv) != ""
	if restoredSweep {
		installRouteSweepPGFixtureKey(t, dir, name)
	}
	configurePerfScale(t, dir, sweep, ports)
	var viewers []perfharness.Viewer
	var caps map[string]int
	if restoredSweep {
		viewers = openRouteSweepPGFixture(t, ctx, dir, name, scale)
	} else if fixtures := os.Getenv(routeSweepSQLiteFixturesEnv); sweep && fixtures != "" {
		viewers = openRouteSweepSQLiteFixture(t, ctx, dir, name, fixtures, scale)
	} else {
		viewers, caps = seedPerfScale(t, ctx, dir, name, scale, sweep, seed)
		if pg := os.Getenv(PerfGatePGEnv); pg != "" {
			copied := time.Now()
			defer perfGatePostgres(t, ctx, dir, name, pg, sweep)()
			t.Logf("%s: copied into PostgreSQL in %s", name, time.Since(copied).Round(time.Millisecond))
		}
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
	if !sweep {
		t.Setenv(PerfTraceEnv, trace)
	}
	var appLog bytes.Buffer
	options := Options{DataDir: dir, CatalogNow: perfGateNow, fixtureNow: perfGateNow, Logger: slog.New(slog.NewTextHandler(&appLog, &slog.HandlerOptions{Level: slog.LevelWarn}))}
	if sweep {
		options.plextvHTTP = &http.Client{Transport: perfMatrixPlexTV{}}
		options.fixtureMediUXTransport = routeSweepMediUXTransport(t)
		// The route sweep uses the same synthetic upload URL as the matrix.
		options.urlImages = staticUntrustedImages{byURL: map[string]struct {
			data []byte
			ct   string
		}{matrixAlbumCoverURL: {makeTestPNG(t, 10, 16), "image/png"}}}
		// The sweep retains statement data through its in-memory collector.
		// Only capture call sites and encode JSONL when retaining raw evidence.
		if os.Getenv("ETHER_PERF_GATE_KEEP") != "" || os.Getenv(PerfTraceEnv) != "" {
			options.fixturePerfTracePath = trace
		}
		options.fixtureDisablePluginScheduler = true
		options.fixtureEphemeralFrontendPorts = true
	}
	a, err := New(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if !sweep && scale.PluginItems > 0 {
		shelves := time.Now()
		if seed != nil && seed.preparedShelf {
			if err := mountPerfPreparedShelves(ctx, a, dir); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			t.Logf("%s: mounted plugin shelves from the clean seed in %s", name, time.Since(shelves).Round(time.Millisecond))
		} else {
			if err := publishPerfPluginShelfFixture(ctx, a, dir, viewers, 1); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			t.Logf("%s: published the plugin shelf fixture for %d viewers in %s", name, len(viewers), time.Since(shelves).Round(time.Millisecond))
		}
	}
	if !sweep && scale.HasSharedCatalogue() {
		if err := pinPerfMoviesContinuation(ctx, a); err != nil {
			t.Fatalf("%s: prepare native Movies continuation: %v", name, err)
		}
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
	// Publish candidate output before opening any client listener. The
	// restarted gate App must serve it without a startup model build.
	if err := a.personalize.Rebuild(ctx, &core.User{ID: -1}); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.ActiveUser(ctx, viewers[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.personalize.Rebuild(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if sweep {
		if perfAppStarted != nil {
			perfAppStarted(a)
		}
		routeReplay[0](ctx, a, options, viewers, trace)
		return nil
	}
	// Background hidden-set publication under evidence churn: its rows
	// written must track the churned keys, not the set (nor the library).
	hiddenChurn, err := perfharness.HiddenChurnRow(ctx, a.availability, scale)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: hidden churn republish wrote %d rows, writer held %s", name, hiddenChurn.RowsMax, hiddenChurn.DBTime)
	clients := gateClients
	if only := os.Getenv("ETHER_PERF_GATE_CLIENTS"); only != "" {
		clients = strings.Split(only, ",")
	}
	cs := gateSequence(perfharness.Only(perfharness.Clients(), clients), quick)
	if steps := os.Getenv("ETHER_PERF_GATE_STEPS"); steps != "" {
		cs = perfharness.OnlySteps(cs, strings.Split(steps, ","))
	}
	live := len(perfharness.OnlySteps(cs, []string{"/livetv/dvrs", "live guide grid 3h", "live hubs"})) > 0
	if live {
		// The next App open detects the same lineup and programme window at
		// both scales before serving the authenticated client replay.
		guideTx, err := a.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := seedPerfMatrixLive(ctx, guideTx, perfGateNow()); err != nil {
			guideTx.Rollback()
			t.Fatalf("%s: seed Live TV guide: %v", name, err)
		}
		if err := guideTx.Commit(); err != nil {
			t.Fatalf("%s: commit Live TV guide: %v", name, err)
		}
	}
	a.Close()
	if live {
		// Plex only exposes the guide to servers with an entitled owner.
		// Use the matrix's offline Plex account on the serving App only.
		options.plextvHTTP = &http.Client{Transport: perfMatrixPlexTV{}}
		cfg, err := config.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		err = cfg.Update(func(c *config.Config) error {
			c.Plex.Token, c.Plex.Claimed = "fixture-plex-owner", true
			return nil
		})
		cfg.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	a, err = New(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if live {
		if err := a.registrar.RefreshOwner(ctx); err != nil {
			t.Fatalf("%s: refresh fixture Plex subscription: %v", name, err)
		}
	}
	a.catalog.FreezeCacheMinute()
	if scale.PluginItems > 0 {
		if _, err := perfharness.PublishPluginShelfFixture(ctx, a.pluginsRT.kindCatalog, dir); err != nil {
			t.Fatal(err)
		}
	}
	if perfAppStarted != nil {
		perfAppStarted(a)
	}
	server := httptest.NewServer(a.Handler())
	defer server.Close()
	a.frontends.start(ctx, server.Listener.Addr())
	// Run serves with the background WAL checkpointer; without it every
	// read searches an ever-growing WAL index, which is not the server.
	cpCtx, stopCheckpoints := context.WithCancel(ctx)
	defer stopCheckpoints()
	go a.checkpointWAL(cpCtx)
	port := server.Listener.Addr().(*net.TCPAddr).Port
	if scale.HasSharedCatalogue() {
		for _, client := range cs {
			if client.Surface == "plex" {
				for n, step := range client.Steps {
					switch step.Name {
					case "live guide grid 3h":
						client.Steps[n].Path = "/tv.plex.providers.epg.xmltv:1/grid?type=1&beginsAt%3E={now}&endsAt%3C={now3h}"
					case "live hubs":
						client.Steps[n].Accept = func(body []byte) bool {
							var page struct {
								MediaContainer struct {
									Hub []struct {
										Metadata []json.RawMessage
									}
								}
							}
							if json.Unmarshal(body, &page) != nil {
								return false
							}
							for _, hub := range page.MediaContainer.Hub {
								if len(hub.Metadata) > 0 {
									return true
								}
							}
							return false
						}
					case "/hubs/sections/movies":
						client.Steps[n].Discover = perfharness.DiscoverFullPlexHubPages
					case "hub more", "hub more p2":
						client.Steps[n].Accept = func(body []byte) bool {
							var page struct {
								MediaContainer struct {
									Metadata []json.RawMessage
								}
							}
							return json.Unmarshal(body, &page) == nil && len(page.MediaContainer.Metadata) == 24
						}
					}
				}
			}
			if client.Name == "infuse-jellyfin" {
				for n, step := range client.Steps {
					switch step.Name {
					case "movies p1 PersonIds":
						client.Steps[n].Path = strings.ReplaceAll(step.Path, "{personId}", perfharness.SharedFilmographyFacetID())
					case "episode detail":
						episode := ids.RatingKeyGUID(perfharness.PairedPortraitEpisode())
						client.Steps[n].Path = strings.ReplaceAll(step.Path, "{episodeId}", episode)
						client.Steps[n].Accept = func(body []byte) bool {
							var item struct {
								ID     string
								People []struct{ PrimaryImageTag string }
							}
							if json.Unmarshal(body, &item) != nil || item.ID != episode {
								return false
							}
							portraits := 0
							for _, person := range item.People {
								if person.PrimaryImageTag != "" {
									portraits++
								}
							}
							return portraits == 2
						}
					}
				}
			}
		}
	}
	var viewing []perfharness.Client
	coldHome := map[[2]string]bool{}
	var plexColdHome bool
	for _, c := range cs {
		for _, step := range c.Steps {
			if step.ColdHome {
				coldHome[[2]string{c.Name, step.Name}] = true
				plexColdHome = plexColdHome || c.Surface == "plex"
			}
		}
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
	clock := newPerfReplayClock()
	r.SetBefore(func(ctx context.Context, phase, client, step string) {
		waited := time.Now()
		a.perf.waitTraces()
		traced := time.Now()
		if !a.quiesce(ctx, 30*time.Second) {
			t.Fatalf("%s: cannot measure %s %s / %s: background work or catalogue generation did not settle", name, phase, client, step)
		}
		clock.record(phase, client, step, traced.Sub(waited), time.Since(traced))
		if phase == "cold" && coldHome[[2]string{client, step}] {
			// Earlier requests can coincidentally hydrate the whole small
			// result page. Start explicit cold Home samples with the same
			// empty metadata cache at both sizes.
			a.catalog.ClearTitleSnapshots()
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
	// A cold Home measures an uncached page with the seeded guide ready.
	// Start and join the live availability check for each Plex viewer without
	// requesting a Home screen. General quiescence only drains work already queued.
	if live && plexColdHome {
		waitPerfPlexLiveHome(t, a, name, viewers[0])
	}
	r.Sequential(ctx, "cold", viewers[:1], cs)
	for range 2 {
		r.Sequential(ctx, "warm", viewers[:1], cs)
	}
	// A second viewer's first pass: the server is warm, that viewer's
	// caches are cold. Reported and gated on its own, so a per-viewer cost
	// that scales shows up beside the owner's.
	if live && plexColdHome {
		waitPerfPlexLiveHome(t, a, name, viewers[1])
	}
	r.Sequential(ctx, "first", viewers[1:2], viewing)
	// A restricted viewer's whole-library episode and season listings page
	// in SQL with their rating cap and plex.tv share filter, not by walking
	// the library.
	restricted := restrictedListings(cs)
	if len(viewers) > perfharness.RestrictedViewer && len(restricted) > 0 {
		if scale.PluginItems > 0 {
			policy := time.Now()
			if err := a.cfg.Update(func(c *config.Config) error {
				c.Availability.MovieMode = config.ModeDigital
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			user := viewers[perfharness.RestrictedViewer]
			if err := a.safety.Put(ctx, user.ID, safety.Policy{BlockedGenres: []string{"Science Fiction"}}); err != nil {
				t.Fatal(err)
			}
			rules := catalog.ViewerRules{Mode: "custom", VisibilityDefault: "show", Exclusions: []core.LibraryExclusion{{
				Action: "hide", MediaType: "movie", Match: "all",
				Rules: []core.CollectionRule{{Field: "studio", Op: "in", Value: json.RawMessage(`["Fixture restricted cut"]`)}},
			}}}
			if err := a.catalog.PutViewerRules(ctx, user.ID, rules); err != nil {
				t.Fatal(err)
			}
			if _, err := stockRestrictedMovieDetail(ctx, a, perfGateNow()); err != nil {
				t.Fatal(err)
			}
			// The new rules are a new policy. Online work moves the items it
			// admits into its cells before the replay reads them.
			if err := store.DrainOnlineWork(ctx, a.db); err != nil {
				t.Fatal(err)
			}
			var admitted int
			if err := a.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM plugin_shelf_viewer v
JOIN plugin_shelf_cell c ON c.library_id=v.library_id AND c.policy_id=v.policy_id
JOIN plugin_shelf_entry e ON e.library_id=c.library_id AND e.cell=c.cell_id AND e.collection_id=0
WHERE v.viewer_id=? AND v.view_id=v.library_id`, user.ID).Scan(&admitted); err != nil || admitted == 0 || admitted*100 >= scale.PluginItems {
				t.Fatalf("%s: restricted plugin shelf generation has %d admitted titles: %v", name, admitted, err)
			}
			t.Logf("%s: restricted viewer policy applied in %s", name, time.Since(policy).Round(time.Millisecond))
		}
		if live && plexColdHome {
			waitPerfPlexLiveHome(t, a, name, viewers[perfharness.RestrictedViewer])
		}
		// A cold pass and a warm one, as the owner gets: the gate compares
		// the large library's least work with the small one's most.
		r.Sequential(ctx, "cold", viewers[perfharness.RestrictedViewer:perfharness.RestrictedViewer+1], restricted)
		r.Sequential(ctx, "warm", viewers[perfharness.RestrictedViewer:perfharness.RestrictedViewer+1], restricted)
		cs = append(cs, restricted...)
		names := map[string]bool{}
		for _, c := range restricted {
			names[c.Name] = true
		}
		for _, res := range r.Results() {
			if !names[res.Client] {
				continue
			}
			t.Logf("%s: restricted %s: %d, %d bytes", name, res.Step, res.Status, res.Bytes)
			if res.Status != http.StatusOK {
				t.Errorf("%s: restricted viewer %s answered %d", name, res.Step, res.Status)
			}
			// Page 1 of each listing must hold titles: an empty container
			// would pass the scale comparison without measuring anything.
			if restrictedListingSteps[res.Step] && res.Bytes < 4096 {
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
	var planEvidenceTime time.Duration
	if os.Getenv(PerfGateEnv) == "1" && (name == "small" || name == "large") &&
		store.DialectOf(a.db) == store.SQLite && len(viewers) > perfharness.RestrictedViewer {
		started := time.Now()
		logPerfShareLabelPlans(t, ctx, a, name, viewers[perfharness.RestrictedViewer].ID)
		planEvidenceTime = time.Since(started)
	}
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
	byTag, _, err := perfharness.ReadTrace(trace)
	if err != nil {
		t.Fatal(err)
	}
	clock.log(t, name, r.Results(), byTag)
	rows := perfharness.Summarize(r.Results(), byTag, cs)
	rows = append(rows, hiddenChurn)
	perfharness.ApplyPageBound(rows, r.Results(), byTag, caps)
	if t.Failed() {
		t.Log(appLog.String())
	}
	t.Logf("%s: replayed in %s", name, (time.Since(start) - planEvidenceTime).Round(time.Millisecond))
	return rows
}

// pinPerfMoviesContinuation stocks the native Movies shelf used by the
// Apple TV pagination checks in the library-scale gate.
func pinPerfMoviesContinuation(ctx context.Context, a *App) error {
	tab := a.libraryRowsTab(ctx, core.LibraryMovies)
	if tab == "" {
		return fmt.Errorf("movie library has no recommendations tab")
	}
	page, err := a.personalize.TemplatePage(ctx, core.LibraryPage(core.LibraryMovies, tab))
	if err != nil {
		return err
	}
	// A native collection gives the two modes the same bounded membership.
	// Recently Added and recommendation shelves vary with the viewer's Home.
	keys := make([]string, 72)
	for i := range keys {
		keys[i] = core.MovieKey(int64(perfharness.SweepAnchorMovie + i)).String()
	}
	collection, err := a.collections.CreateSpecDeferred(ctx, core.CollectionSpec{
		Name: "Movies continuation fixture", MediaType: string(core.TypeMovie), BrowseInApps: true,
		Sources: []core.CollectionSource{{Kind: "titles", Keys: keys}},
	})
	if err != nil {
		return err
	}
	if _, err := a.collections.Rebuild(ctx, collection.ID); err != nil {
		return err
	}
	row := core.Row{
		Source:    core.RowSource{Kind: personalize.SourceCollection, Params: map[string]string{"collection": collection.ID}},
		Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2, Audience: core.Audience{Mode: core.AudienceEveryone}},
	}
	page.Rows = slices.Insert(page.Rows, min(1, len(page.Rows)), row)
	_, err = a.personalize.SavePage(ctx, page)
	return err
}

// The promoted endpoint serves the Home page, whose default catalogue
// suggestions do not place a plugin library's facet shelves. Place the
// fixture's eligible facet producers through the same page save as Designer.
// publishPerfPluginShelfFixture registers the seeded plugin library as a
// host kind, adds its collection view, publishes every viewer's shelves and
// places its facet rows on Home. The host kind lives in memory: an App
// started later on the same database registers it again with
// registerPerfPluginShelfFixture.
//
// The collection is one viewer's import, which is personal content, so it
// holds the items of a library factor times smaller: a scaling sweep grows
// the library and keeps each viewer's own data the same size.
func publishPerfPluginShelfFixture(ctx context.Context, a *App, dir string, viewers []perfharness.Viewer, factor int) error {
	lib, err := publishPerfPluginShelfAdmission(ctx, a, dir, viewers, factor)
	if err != nil {
		return err
	}
	return placePerfPluginHomeFacets(ctx, a, lib)
}

func mountPerfPreparedShelves(ctx context.Context, a *App, dir string) error {
	lib, err := registerPerfPluginShelfFixture(ctx, a, dir)
	if err != nil {
		return err
	}
	if err := store.DrainOnlineWork(ctx, a.db); err != nil {
		return err
	}
	return placePerfPluginHomeFacets(ctx, a, lib)
}

func publishPerfPluginShelfAdmission(ctx context.Context, a *App, dir string, viewers []perfharness.Viewer, factor int) (core.Library, error) {
	lib, err := registerPerfPluginShelfFixture(ctx, a, dir)
	if err != nil {
		return core.Library{}, err
	}
	var items int
	if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plugin_items WHERE library_id=?`, lib.ID).Scan(&items); err != nil {
		return core.Library{}, err
	}
	collection, err := seedPerfPluginShelfCollection(ctx, a, lib, viewers[0].ID, items/max(factor, 1))
	if err != nil {
		return core.Library{}, err
	}
	adapter := a.pluginsRT.kindCatalog
	for _, entry := range viewers {
		viewer, err := a.users.PolicyUser(ctx, entry.ID)
		if err != nil {
			return core.Library{}, err
		}
		if viewer == nil || !viewer.AllowsLibrary(lib.ID) {
			if entry.Restricted {
				continue // A restricted viewer's library grants are its own.
			}
			return core.Library{}, fmt.Errorf("fixture viewer %d cannot open plugin library %d", entry.ID, lib.ID)
		}
		policy := a.pluginShelfViewerPolicy(viewer)
		for _, view := range []core.Library{lib, collection} {
			if err := adapter.PublishViewerShelfAdmission(ctx, view, viewer.ID, policy); err != nil {
				return core.Library{}, err
			}
		}
	}
	// Publication registers the policies and queues the index build. The
	// gate never calls Run, so nothing serves online work: run it here, in
	// the same bounded steps the server runs after it listens.
	if err := store.DrainOnlineWork(ctx, a.db); err != nil {
		return core.Library{}, err
	}
	return lib, nil
}

func registerPerfPluginShelfFixture(ctx context.Context, a *App, dir string) (core.Library, error) {
	adapter := a.pluginsRT.kindCatalog
	lib, err := perfharness.PublishPluginShelfFixture(ctx, adapter, dir)
	if err != nil {
		return core.Library{}, err
	}
	if !adapter.IsPluginLibraryActive(ctx, lib) {
		return core.Library{}, fmt.Errorf("plugin shelf fixture library %d is inactive", lib.ID)
	}
	return lib, nil
}

func placePerfPluginHomeFacets(ctx context.Context, a *App, lib core.Library) error {
	page, _ := a.personalize.Page(ctx, core.PageHome)
	var rows []core.Row
	for _, field := range []string{"genre", "length"} {
		buckets, err := a.pluginsRT.kindCatalog.ShelfFacetBuckets(ctx, lib, field, 400)
		if err != nil {
			return err
		}
		if len(buckets) == 0 {
			return fmt.Errorf("fixture plugin Home facet %q has no buckets", field)
		}
		for _, bucket := range buckets {
			rows = append(rows, core.Row{
				Name: bucket.Label, Source: core.RowSource{Kind: personalize.KindPluginFacet},
				PickedHub: fmt.Sprintf("plugin:%d:facet:%s:%s", lib.ID, field, bucket.ID),
				Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: core.Audience{Mode: core.AudienceEveryone}},
			})
		}
	}
	page.Rows = append(rows, page.Rows...)
	_, err := a.personalize.SavePage(ctx, page)
	return err
}

func seedPerfPluginShelfCollection(ctx context.Context, a *App, source core.Library, owner int64, size int) (core.Library, error) {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return core.Library{}, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT seq FROM plugin_items
		WHERE library_id=? AND seq<=? AND (seq%23=0 OR seq>?) ORDER BY seq`, source.ID, size, size-max(1, size/125))
	if err != nil {
		return core.Library{}, err
	}
	var keys []core.RatingKey
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			rows.Close()
			return core.Library{}, err
		}
		keys = append(keys, core.PluginKey(seq))
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return core.Library{}, err
	}
	const name = "Field Clip Collection"
	id, err := collections.ImportTitlesTx(ctx, tx, 0, owner, name, keys, perfGateNow())
	if err != nil {
		return core.Library{}, err
	}
	if err := tx.Commit(); err != nil {
		return core.Library{}, err
	}
	return a.libraries.CreateCollection(ctx, name, id, core.PluginMediaType(source.PluginID, source.KindKey), source.Present)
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
func perfGatePostgres(t *testing.T, ctx context.Context, dir, name, rawURL string, dedicatedDB ...bool) func() {
	t.Helper()
	admin, err := sql.Open(store.PostgresDriverName, rawURL)
	if err != nil {
		t.Fatal(err)
	}
	name = regexp.MustCompile(`[^a-z0-9_]+`).ReplaceAllString(strings.ToLower(name), "_")
	name = name[:min(len(name), 18)]
	schema := fmt.Sprintf("ether_gate_%s_%d", name, time.Now().UnixNano())
	u, err := url.Parse(rawURL)
	if err != nil {
		admin.Close()
		t.Fatal(err)
	}
	dedicated := len(dedicatedDB) > 0 && dedicatedDB[0]
	if dedicated {
		if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+schema); err != nil {
			admin.Close()
			t.Fatal(err)
		}
		u.Path, u.RawPath = "/"+schema, ""
	} else if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	drop := func() {
		defer admin.Close()
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if dedicated {
			if err := dropRouteSweepDatabase(cleanup, admin, schema); err != nil {
				t.Error(err)
			}
		} else if _, err := admin.ExecContext(cleanup, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	}
	ready := false
	defer func() {
		if !ready {
			drop()
		}
	}()
	q := u.Query()
	if dedicated {
		q.Set("search_path", "public")
	} else {
		q.Set("search_path", schema)
	}
	u.RawQuery = q.Encode()
	if err := clusterconfig.Init(store.WithRestoreNow(ctx, perfGateNow()), clusterconfig.InitOptions{DataDir: dir, DatabaseURL: u.String()}); err != nil {
		t.Fatal(err)
	}
	ready = true
	return drop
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

// cloneFile copies src to dst, as a copy-on-write clone where the file
// system has one (APFS clonefile, FICLONE on XFS or btrfs).
func cloneFile(src, dst string) error {
	_, err := cloneOrCopyFile(src, dst)
	return err
}

// cloneOrCopyFile replaces dst with a copy of src and reports whether the copy
// is a clone. A clone shares src's blocks and costs the same at any file size;
// the fallback copies every byte.
func cloneOrCopyFile(src, dst string) (bool, error) {
	if err := os.Remove(dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if cloneFileNative(src, dst) == nil {
		return true, nil
	}
	in, err := os.Open(src)
	if err != nil {
		return false, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return false, err
	}
	_, copyErr := io.Copy(out, in)
	return false, errors.Join(copyErr, out.Close())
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
