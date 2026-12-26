package app

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/store"
)

// The upgrade interaction gate.
//
// Beta 8's flows ticker was a background writer the writer gate took for a
// client: every second it took the writer ahead of the online upgrade's
// 1.35 s CREATE INDEX and cancelled it. This test makes the route sweep's
// library an upgrade that still has to build the client sort indexes,
// holds the first build open inside its writer turn (store.HoldIndexBuilds,
// not a sleep) while the server idles, and then fails if anything took or
// waited for the writer as a client, or if the build was cancelled or
// passed over. One viewer request is then served while the build still
// holds the writer, and the build finishes once it is let go.

// pendingTitleIndexes makes db an upgrade from a release without this one's
// title indexes: none of them built and their migration unrecorded. The
// server then builds them as online upgrade work.
func pendingTitleIndexes(t *testing.T) func(*sql.DB) {
	return func(db *sql.DB) {
		t.Helper()
		for _, name := range []string{"catalog_titles_children", "catalog_titles_released", "catalog_titles_popular", "catalog_titles_ranked_children"} {
			if _, err := db.ExecContext(t.Context(), "DROP INDEX IF EXISTS "+name); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.ExecContext(t.Context(), `DELETE FROM schema_migrations WHERE component=? AND version>1`, catalog.TitleIndexMigration); err != nil {
			t.Fatal(err)
		}
	}
}

// titleIndexesBuilt reports whether the server finished the upgrade's title
// indexes.
func titleIndexesBuilt(ctx context.Context, db *sql.DB) (bool, error) {
	var done bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=3)`, catalog.TitleIndexMigration).Scan(&done)
	return done, err
}

// heldIndexBuild holds the first online index build open until release.
type heldIndexBuild struct {
	once    sync.Once
	held    chan string
	release chan struct{}
}

// holdFirstIndexBuild makes the first index build of this process wait,
// inside its writer turn on SQLite, until the returned hold is released.
// Call it inside the bubble: its channels must be the bubble's.
func holdFirstIndexBuild(t *testing.T) *heldIndexBuild {
	h := &heldIndexBuild{held: make(chan string, 1), release: make(chan struct{})}
	restore := store.HoldIndexBuilds(func(ctx context.Context, index string) {
		first := false
		h.once.Do(func() { first = true })
		if !first {
			return
		}
		h.held <- index
		select {
		case <-h.release:
		case <-ctx.Done():
		}
	})
	t.Cleanup(restore)
	return h
}

// upgradeCensus is what an idle server did while an online index build held
// on.
type upgradeCensus struct {
	backend, scale string
	index          string
	window         time.Duration
	origins        []store.CensusOrigin
	builds         store.IndexBuilds
	viewerStatus   int
	viewerErr      error
	stillHeld      bool
	finished       bool
	failed         []string
}

// runUpgradeCensus boots the server on a copy of the fixture at scale made
// an upgrade (pendingTitleIndexes), waits for the first index build to
// hold, counts the idle server's database work for window while it holds,
// serves one viewer request, and lets the build finish.
func runUpgradeCensus(t *testing.T, backend string, scale censusScale, settle, window time.Duration, during func(t *testing.T, s *idleServer)) upgradeCensus {
	t.Helper()
	dir := t.TempDir()
	owner := prepareCensusDataDir(t, dir, backend, scale, pendingTitleIndexes(t))
	withoutInternet(t)
	result := upgradeCensus{backend: backend, scale: scale.name}
	synctest.Test(t, func(t *testing.T) {
		hold := holdFirstIndexBuild(t)
		s := startIdleServer(t, dir, owner)
		defer s.stop()
		released := false
		defer func() {
			if !released {
				close(hold.release)
			}
		}()
		// Start-up settles and the upgrade work reaches its first build.
		for deadline := time.Now().Add(settle); result.index == "" && time.Now().Before(deadline); {
			select {
			case result.index = <-hold.held:
			default:
				s.idle(time.Minute)
			}
		}
		if result.index == "" {
			t.Fatalf("no online index build began in %s of start-up", settle)
		}
		census := store.StartCensus()
		defer census.Stop()
		if during != nil {
			during(t, s)
		}
		started := time.Now()
		s.idle(window)
		result.window = time.Since(started)
		// A viewer while the build still holds the writer.
		status, body, err := s.get("/library/sections")
		result.viewerStatus, result.viewerErr = status, err
		if err == nil && status != 200 {
			result.viewerErr = fmt.Errorf("status %d: %.200s", status, body)
		}
		select {
		case <-hold.release:
		default:
			result.stillHeld = true
		}
		census.Stop()
		result.origins = census.Origins()
		// Let the build go: the upgrade finishes.
		close(hold.release)
		released = true
		for deadline := time.Now().Add(settle); !result.finished && time.Now().Before(deadline); {
			s.idle(time.Minute)
			done, err := titleIndexesBuilt(t.Context(), s.a.db)
			if err != nil {
				t.Fatal(err)
			}
			result.finished = done
		}
		result.failed = store.UpgradeProgress(t.Context(), s.a.db).Failed
		result.builds = store.OnlineIndexBuilds(t.Context(), s.a.db)
	})
	return result
}

// Holding an SQLite build past the stall threshold can publish one upgrade
// health event. The Problems subscriber may queue once while recording it.
func allowedProblemEventWait(backend string, o store.CensusOrigin) bool {
	return backend == "sqlite" && o.Origin == "problem events" && !o.Unattributed && o.QueuedBehindIndexBuild == 1
}

// The feed upgrade retries after the SQLite writer wait times out. Allow at
// most the equivalent of one wait per ten seconds in the census window.
func availabilityUpgradeWaitLimit(c upgradeCensus, o store.CensusOrigin) int64 {
	if c.backend == "sqlite" && o.Origin == availabilityFeedUpgradeOrigin && !o.Unattributed {
		return int64(c.window / (10 * time.Second))
	}
	return 0
}

// checkUpgradeCensus distinguishes background-work budgets from failures
// to serve the viewer or finish the upgrade in the expected order.
func checkUpgradeCensus(findings *censusFindings, c upgradeCensus) {
	at := c.backend + " " + c.scale
	var failures []string
	for _, o := range c.origins {
		if f := censusRequestBackgroundFailure(at, o); f != "" {
			failures = append(failures, f)
		}
		switch {
		case strings.HasPrefix(o.Origin, "http"):
			// The viewer's request: a client may write and wait.
		case o.Unattributed && o.Statements+o.Transactions() > 0:
			findings.countWork(fmt.Sprintf("%s: %d statements during the build from work that names no origin: %s%s", at, o.Statements, o.Origin, censusTopSQL(o)))
		default:
			findings.countWork(censusAllowanceFailures(at+" during the build", o, c.window)...)
		}
		if o.ForegroundTurns > 0 && !strings.HasPrefix(o.Origin, "http") {
			failures = append(failures, fmt.Sprintf("%s: background origin %q took %d writer turns as a client while %s was building: it would go ahead of the build%s", at, o.Origin, o.ForegroundTurns, c.index, censusTopSQL(o)))
		}
		if o.QueuedBehindIndexBuild > availabilityUpgradeWaitLimit(c, o) && !strings.HasPrefix(o.Origin, "http") && !allowedProblemEventWait(c.backend, o) {
			failures = append(failures, fmt.Sprintf("%s: background origin %q waited %d times for the writer as a client behind %s%s", at, o.Origin, o.QueuedBehindIndexBuild, c.index, censusTopSQL(o)))
		}
		if o.PassedOverIndexBuild > 0 {
			failures = append(failures, fmt.Sprintf("%s: origin %q took the writer ahead of the waiting build %d times", at, o.Origin, o.PassedOverIndexBuild))
		}
	}
	if c.builds.Interrupted > 0 || c.builds.PassedOver > 0 {
		failures = append(failures, fmt.Sprintf("%s: the online index builds were interrupted %d times and passed over %d times", at, c.builds.Interrupted, c.builds.PassedOver))
	}
	if c.viewerErr != nil {
		failures = append(failures, fmt.Sprintf("%s: a viewer was not served while %s was building: %v", at, c.index, c.viewerErr))
	}
	if !c.stillHeld {
		failures = append(failures, fmt.Sprintf("%s: the build of %s had ended before the viewer's request", at, c.index))
	}
	if !c.finished {
		failures = append(failures, fmt.Sprintf("%s: the client sort indexes were not built once the hold was released (failed: %v)", at, c.failed))
	}
	if len(c.failed) != 0 {
		failures = append(failures, fmt.Sprintf("%s: the online upgrade failed: %v", at, c.failed))
	}
	findings.failures = append(findings.failures, failures...)
}

func writeUpgradeCensus(w *bytes.Buffer, c upgradeCensus) {
	writeCensusTable(w, idleCensus{backend: c.backend, scale: c.scale + " while " + c.index + " builds", window: c.window, origins: c.origins})
	// Background writers may wait behind the build, so the gate does not
	// fail them; name them so a reader sees what was excluded.
	var background []string
	for _, o := range c.origins {
		if o.BackgroundBehindIndexBuild > 0 {
			background = append(background, fmt.Sprintf("%s (%d)", o.Origin, o.BackgroundBehindIndexBuild))
		}
		if allowedProblemEventWait(c.backend, o) {
			fmt.Fprintf(w, "\nAllowed one foreground writer wait from %q behind %s.\n", o.Origin, c.index)
		}
		if limit := availabilityUpgradeWaitLimit(c, o); limit > 0 && o.QueuedBehindIndexBuild > 0 {
			fmt.Fprintf(w, "\nAvailability feed upgrade foreground waits behind %s: %d (limit %d in %s).\n", c.index, o.QueuedBehindIndexBuild, limit, c.window)
		}
	}
	if len(background) == 0 {
		background = append(background, "none")
	}
	fmt.Fprintf(w, "\nCounted as background, allowed to wait behind %s (waits): %s.\n", c.index, strings.Join(background, ", "))
	fmt.Fprintf(w, "\nIndex builds: %d built, %d interrupted, %d passed over, %d deferred to another session. Viewer request during the build: %d (%v). Upgrade finished after release: %v.\n",
		c.builds.Built, c.builds.Interrupted, c.builds.PassedOver, c.builds.Deferred, c.viewerStatus, c.viewerErr, c.finished)
}

// TestUpgradeIndexBuildAtIdle is the upgrade interaction gate: while an
// online index build holds the writer on an idle server, background work
// cannot take a client turn, and only the named Problems subscriber and
// availability feed upgrade may wait within their limits.
// The build is never cancelled or passed over, a viewer is served, and the
// build finishes.
func TestUpgradeIndexBuildAtIdle(t *testing.T) {
	backend := censusBackend(t)
	settle := censusMinutes(t, dbCensusSettleEnv, 10)
	window := censusMinutes(t, dbCensusWindowEnv, 60)
	var report bytes.Buffer
	findings := censusFindings{reportWork: os.Getenv(perfCIReleaseGateEnv) == "1"}
	for _, scale := range censusScales[:1] {
		t.Run(scale.name, func(t *testing.T) {
			c := runUpgradeCensus(t, backend, scale, settle, window, nil)
			writeUpgradeCensus(&report, c)
			checkUpgradeCensus(&findings, c)
		})
	}
	writeCensusFindings(&report, findings)
	t.Log("\n" + report.String())
	if path := os.Getenv(dbCensusReportEnv); path != "" {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = f.Write(report.Bytes())
			f.Close()
		}
		if err != nil {
			t.Error(err)
		}
	}
	for _, f := range findings.failures {
		t.Error(f)
	}
}

func TestUpgradeCensusAllowsOneProblemEventWriterWait(t *testing.T) {
	for _, tc := range []struct {
		name, origin string
		counts       store.CensusCounts
		blocked      bool
	}{
		{"single Problems wait", "problem events", store.CensusCounts{QueuedBehindIndexBuild: 1}, false},
		{"second Problems wait", "problem events", store.CensusCounts{QueuedBehindIndexBuild: 2}, true},
		{"other subscriber", "unattributed: events.(*Bus).SubscribeFunc.func1", store.CensusCounts{QueuedBehindIndexBuild: 1}, true},
		{"Problems client turn", "problem events", store.CensusCounts{QueuedBehindIndexBuild: 1, ForegroundTurns: 1}, true},
		{"Problems jumps the queue", "problem events", store.CensusCounts{QueuedBehindIndexBuild: 1, PassedOverIndexBuild: 1}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var findings censusFindings
			checkUpgradeCensus(&findings, upgradeCensus{
				backend: "sqlite", scale: "1x", index: "catalog_titles_children", stillHeld: true, finished: true,
				origins: []store.CensusOrigin{{Origin: tc.origin, CensusCounts: tc.counts}},
			})
			if got := len(findings.failures) > 0; got != tc.blocked {
				t.Fatalf("blocked = %v, want %v, findings = %v", got, tc.blocked, findings.failures)
			}
		})
	}
}

func TestUpgradeCensusLimitsAvailabilityWriterWaits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		counts  store.CensusCounts
		blocked bool
	}{
		{"six waits in a minute", store.CensusCounts{QueuedBehindIndexBuild: 6}, false},
		{"seven waits in a minute", store.CensusCounts{QueuedBehindIndexBuild: 7}, true},
		{"a client turn", store.CensusCounts{QueuedBehindIndexBuild: 1, ForegroundTurns: 1}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var findings censusFindings
			checkUpgradeCensus(&findings, upgradeCensus{
				backend: "sqlite", scale: "1x", index: "catalog_titles_children", window: time.Minute, stillHeld: true, finished: true,
				origins: []store.CensusOrigin{{Origin: availabilityFeedUpgradeOrigin, CensusCounts: tc.counts}},
			})
			if got := len(findings.failures) > 0; got != tc.blocked {
				t.Fatalf("blocked = %v, want %v, findings = %v", got, tc.blocked, findings.failures)
			}
		})
	}
}
