package app

import (
	"bytes"
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

// regressionTickerOrigin names the deliberate regression below.
const regressionTickerOrigin = "deliberate regression: a write transaction every second"

// startWriteTicker brings back beta 8's flows loop on the idle server: a
// write transaction every second with nothing to write, begun as any loop
// begins one, without asking for a background turn.
func startWriteTicker(t *testing.T, s *idleServer) {
	ctx := perftrace.WithOrigin(s.ctx, regressionTickerOrigin)
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			tx, err := s.a.db.BeginTx(ctx, nil)
			if err != nil {
				continue
			}
			var n int
			_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE component=''`).Scan(&n)
			_ = tx.Commit()
		}
	}()
}

// TestDatabaseCensusCatchesABackgroundWriter proves the two gates above
// still catch the bug they were written for: with beta 8's one-second write
// ticker back, both fail and name it.
func TestDatabaseCensusCatchesABackgroundWriter(t *testing.T) {
	backend := censusBackend(t)
	settle := censusMinutes(t, dbCensusSettleEnv, 10)
	const window = 5 * time.Minute
	scale := censusScales[0]
	named := func(t *testing.T, gate string, failures []string) {
		t.Helper()
		for _, f := range failures {
			if strings.Contains(f, regressionTickerOrigin) {
				t.Logf("%s caught it: %s", gate, f)
				return
			}
		}
		t.Errorf("%s did not name the one-second write ticker; its failures were:\n%s", gate, strings.Join(failures, "\n"))
	}
	t.Run("idle", func(t *testing.T) {
		c := runIdleCensus(t, backend, scale, settle, window, startWriteTicker)
		named(t, "the idle census", idleCensusFindings(false, []idleCensus{c}).failures)
	})
	t.Run("upgrade", func(t *testing.T) {
		c := runUpgradeCensus(t, backend, scale, settle, window, startWriteTicker)
		var findings censusFindings
		checkUpgradeCensus(&findings, c)
		named(t, "the upgrade gate", findings.failures)
		if backend == "sqlite" && !slices.ContainsFunc(c.origins, func(o store.CensusOrigin) bool {
			return o.Origin == regressionTickerOrigin && o.QueuedBehindIndexBuild > 0
		}) {
			t.Errorf("the SQLite census did not record the one-second write ticker queueing behind %s", c.index)
		}
	})
}

func TestCensusCISeparatesCountsFromPriorityAndUpgradeFailures(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			work := store.CensusOrigin{Origin: "polling worker", CensusCounts: store.CensusCounts{
				Statements: 20, Rows: 200, Writes: 1, WriteTxns: 1, BackgroundTurns: 1,
			}}
			unattributed := store.CensusOrigin{Origin: "unattributed worker", Unattributed: true, CensusCounts: store.CensusCounts{Statements: 1}}
			small := idleCensus{backend: backend, scale: "1x", window: time.Hour}
			large := idleCensus{backend: backend, scale: "10x", window: time.Hour, origins: []store.CensusOrigin{work, unattributed}}
			pair := []idleCensus{small, large}
			strict, ci := idleCensusFindings(false, pair), idleCensusFindings(true, pair)
			if len(ci.failures) != 0 || len(strict.diagnostics) != 0 || !slices.Equal(ci.diagnostics, strict.failures) {
				t.Fatalf("manual checks must remain strict and CI must report the same work: %+v / %+v", strict, ci)
			}
			for _, want := range []string{"transactions begun", "write statements", "SQLite writer turns", "names no origin", "idle work grows", "idle reads grow"} {
				if !strings.Contains(strings.Join(ci.diagnostics, "\n"), want) {
					t.Errorf("missing %q: %v", want, ci.diagnostics)
				}
			}

			pair[1].origins[1].PassedOverIndexBuild = 1
			ci = idleCensusFindings(true, pair)
			if len(ci.failures) != 1 || !strings.Contains(ci.failures[0], "took the turn ahead") {
				t.Fatalf("the priority violation must block even without attribution: %+v", ci)
			}
			upgrade := upgradeCensus{
				backend: backend, scale: "1x", index: "test index", window: time.Hour,
				origins: []store.CensusOrigin{work, unattributed}, stillHeld: true,
				viewerErr: errors.New("viewer was not served"),
			}
			ci = censusFindings{reportWork: true}
			checkUpgradeCensus(&ci, upgrade)
			if len(ci.failures) != 2 || len(ci.diagnostics) != 4 {
				t.Fatalf("upgrade completion and viewer errors must block independently of work: %+v", ci)
			}
			var report bytes.Buffer
			writeCensusFindings(&report, ci)
			for _, want := range []string{"Census verdicts: 2 blocking, 4 report-only.", "Report-only census diagnostics:", "viewer was not served", "names no origin"} {
				if !strings.Contains(report.String(), want) {
					t.Errorf("missing %q in census report:\n%s", want, &report)
				}
			}
		})
	}
}

func TestCensusForegroundWriterPriorityWithoutOrigin(t *testing.T) {
	worker := store.CensusOrigin{
		Origin:       "unattributed worker",
		Unattributed: true,
		CensusCounts: store.CensusCounts{Statements: 1, ForegroundTurns: 1},
	}
	for _, mode := range []struct {
		name       string
		reportWork bool
	}{{name: "strict"}, {name: "report-only", reportWork: true}} {
		t.Run(mode.name, func(t *testing.T) {
			idle := idleCensus{backend: "sqlite", scale: "1x", window: time.Hour, origins: []store.CensusOrigin{worker}}
			upgrade := upgradeCensus{
				backend: "sqlite", scale: "1x", index: "test index", window: time.Hour,
				origins: []store.CensusOrigin{worker}, stillHeld: true, finished: true,
			}
			idleFindings := idleCensusFindings(mode.reportWork, []idleCensus{idle})
			upgradeFindings := censusFindings{reportWork: mode.reportWork}
			checkUpgradeCensus(&upgradeFindings, upgrade)
			for _, check := range []struct {
				name, priority string
				findings       censusFindings
			}{
				{"idle", "took 1 foreground writer turns", idleFindings},
				{"online build", "took 1 writer turns as a client", upgradeFindings},
			} {
				failures, diagnostics := check.findings.failures, check.findings.diagnostics
				if !slices.ContainsFunc(failures, func(f string) bool { return strings.Contains(f, check.priority) }) {
					t.Errorf("%s writer priority was not a blocking failure: %+v", check.name, check.findings)
				}
				if mode.reportWork && (len(failures) != 1 || len(diagnostics) != 1 || !strings.Contains(diagnostics[0], "names no origin")) {
					t.Errorf("%s should report only the missing origin as a diagnostic: %+v", check.name, check.findings)
				}
				if !mode.reportWork && (len(failures) != 2 || len(diagnostics) != 0) {
					t.Errorf("%s should block on both findings in strict mode: %+v", check.name, check.findings)
				}
			}
		})
	}
}

func TestCensusCatalogueClockTracksAirings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		db, err := store.Open(ctx, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := db.ExecContext(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		}
		at := perfGateNow()
		old, upcoming := at.Add(-time.Hour).Unix(), at.Add(2*time.Minute).Unix()
		show, season := core.ShowKey(1), core.SeasonKey(1, 1)
		exec(`INSERT INTO catalog_titles(key,type,title,show_key,season,episode,released_ts) VALUES
			(?,'show','Series',0,0,0,?), (?,'season','Season',?,1,0,?),
			(?,'episode','Earlier episode',?,1,1,?), (?,'episode','Upcoming episode',?,1,2,?)`,
			show, old, season, show, old, core.EpisodeKey(1, 1, 1), show, old, core.EpisodeKey(1, 1, 2), show, upcoming)
		// Store the snapshot at the fixture time independent of the SQL clock.
		exec(`UPDATE catalog_titles SET show_added_ts=? WHERE key=?`, old, show)
		exec(`UPDATE catalog_titles SET season_added_ts=?,season_premiere_ts=? WHERE key=?`, old, old, season)
		exec(`UPDATE catalog_show_added_cursor SET ts=?,episode_key=? WHERE id=1`, at.Add(24*time.Hour).Unix(), int64(math.MaxInt64))

		c, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(censusCatalogNow))
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.RunFeatureWorkers(ctx)
		}()
		defer func() {
			cancel()
			<-done
			c.Close()
		}()

		check := func(wantCursor, wantAdded int64) {
			t.Helper()
			synctest.Wait()
			var cursor, showAdded, seasonAdded int64
			if err := db.QueryRowContext(ctx, `SELECT a.ts, sh.show_added_ts, se.season_added_ts
				FROM catalog_show_added_cursor a CROSS JOIN catalog_titles sh CROSS JOIN catalog_titles se
				WHERE a.id=1 AND sh.key=? AND se.key=?`, show, season).Scan(&cursor, &showAdded, &seasonAdded); err != nil {
				t.Fatal(err)
			}
			if cursor != wantCursor || showAdded != wantAdded || seasonAdded != wantAdded {
				t.Fatalf("cursor, show and season dates = (%d, %d, %d), want (%d, %d, %d)",
					cursor, showAdded, seasonAdded, wantCursor, wantAdded, wantAdded)
			}
		}
		check(at.Unix(), old)
		time.Sleep(time.Minute + time.Second)
		check(at.Unix(), old)
		time.Sleep(time.Minute)
		check(upcoming, upcoming)
	})
}
