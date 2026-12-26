package catalog

import (
	"database/sql/driver"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite"
)

func TestNextLineupBoundary(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	add := func(key core.RatingKey, kind core.MediaType, at time.Time) {
		t.Helper()
		if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: kind, Title: "Lineup title", Released: at}, false); err != nil {
			t.Fatal(err)
		}
	}
	check := func(at time.Time, cfg config.Availability, want time.Time) {
		t.Helper()
		got, err := c.NextLineupBoundary(ctx, at, cfg)
		if err != nil || !got.Equal(want) {
			t.Fatalf("next lineup boundary at %v: got %v (%v), want %v", at, got, err, want)
		}
	}
	immediate := config.Availability{Mode: config.ModeImmediate}
	check(now, immediate, time.Time{})
	air := now.Add(time.Hour)
	add(core.EpisodeKey(99, 1, 1), core.TypeEpisode, air)
	check(now, immediate, air)
	check(air, immediate, time.Time{})
	playableShows := config.Availability{MovieMode: config.ModeImmediate, ShowMode: config.ModePlayable}
	check(air, playableShows, air.Add(24*time.Hour))

	movie := core.MovieKey(101)
	add(movie, core.TypeMovie, now.Add(-180*24*time.Hour))
	home := now.Add(-24*time.Hour + 10*time.Minute)
	if _, err := c.db.ExecContext(ctx, "INSERT INTO catalog_home_release(key,checked,earliest_ts) VALUES (?,1,?)", movie, home.Unix()); err != nil {
		t.Fatal(err)
	}
	check(now, config.Availability{Mode: config.ModeDigital, HomeReleaseOffsetDays: 1}, now.Add(10*time.Minute))
}

func TestNextBrowseBoundarySharesSameSecondProbe(t *testing.T) {
	c := newChunkTestCatalog(t)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	availability := config.Availability{Mode: config.ModeImmediate}
	check := func(at, want time.Time, reads bool) {
		t.Helper()
		ctx, stats := store.WithQueryStats(t.Context())
		got, err := c.NextBrowseBoundary(ctx, at, availability, false)
		if err != nil || !got.Equal(want) || (stats.Queries() != 0) != reads {
			t.Fatalf("at %s: got boundary %s, queries %d, err %v, want %s and probe=%t", at, got, stats.Queries(), err, want, reads)
		}
	}
	check(now, time.Time{}, true)
	check(now.Add(time.Millisecond), time.Time{}, false)
	future := now.Add(time.Minute)
	if err := c.UpsertTitle(t.Context(), core.Title{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "Premiere", Released: future}, true); err != nil {
		t.Fatal(err)
	}
	check(now, future, true)
	check(now.Add(time.Second), future, true)
	check(future, time.Time{}, true)
}

func TestNextBrowseBoundaryKeepsNativeReleaseAndGateInstants(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for _, row := range []struct {
		key              core.RatingKey
		kind             core.MediaType
		release, lastAir int64
		browsable, adult int
	}{
		{core.MovieKey(1), core.TypeMovie, now.Add(time.Second).Unix(), 0, 1, 1},
		{core.MovieKey(2), core.TypeMovie, 0, 0, 1, 0},
		{core.MovieKey(3), core.TypeMovie, now.Add(time.Minute).Unix(), 0, 1, 0},
		{core.ShowKey(4), core.TypeShow, now.Add(2 * time.Minute).Unix(), now.Add(5 * time.Minute).Unix(), 1, 0},
		{core.SeasonKey(4, 1), core.TypeSeason, now.Add(3 * time.Minute).Unix(), 0, 0, 0},
		{core.EpisodeKey(4, 1, 1), core.TypeEpisode, now.Add(4 * time.Minute).Unix(), 0, 0, 0},
		{core.ShowKey(5), core.TypeShow, now.Add(-24*time.Hour + 6*time.Minute).Unix(), 0, 0, 0},
		{core.MovieKey(6), core.TypeMovie, now.Add(-2*time.Hour + 7*time.Minute).Unix(), 0, 0, 0},
		{core.EpisodeKey(5, 1, 1), core.TypeEpisode, now.Add(-24*time.Hour + 8*time.Minute).Unix(), 0, 0, 0},
	} {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,released_ts,last_air_ts,browsable,adult)
			VALUES (?,?,?,?,?,?)`, row.key, row.kind, row.release, row.lastAir, row.browsable, row.adult); err != nil {
			t.Fatal(err)
		}
	}
	c.SetConsoleGateFilter(func() core.Filter {
		return core.Filter{
			GatePolicy: "test", GateNow: now.Unix(), GateShowAired: true,
			MovieGateCutoff: now.Add(-2 * time.Hour).Unix(), ShowGateCutoff: now.Add(-24 * time.Hour).Unix(),
		}
	})
	availability := config.Availability{MovieMode: config.ModeImmediate, ShowMode: config.ModePlayable}
	for i := range 8 {
		at := now.Add(time.Duration(i) * time.Minute)
		want := at.Add(time.Minute)
		got, err := c.NextBrowseBoundary(ctx, at, availability, false)
		if err != nil || !got.Equal(want) {
			t.Fatalf("at %s: boundary %s, err %v, want %s", at, got, err, want)
		}
	}
}

func TestNextLineupBoundarySQLiteReleaseSeeks(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	planDB, err := store.OpenSQLitePlanReader(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer planDB.Close()

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	first := now.Add(time.Minute)
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,released_ts,browsable)
		VALUES(?,'movie',?,0),(?,'movie',?,1)`, core.MovieKey(1), first.Unix(), core.MovieKey(2), first.Add(time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	store.CaptureStatementArgs(true)
	defer store.CaptureStatementArgs(false)
	measure := func() int64 {
		t.Helper()
		request, stats := store.WithQueryStats(ctx)
		got, err := c.NextLineupBoundary(request, now, config.Availability{Mode: config.ModePlayable})
		if err != nil || !got.Equal(first) {
			t.Fatalf("lineup boundary = %v, err %v, want %v", got, err, first)
		}
		statements := stats.Statements()
		if len(statements) != 1 || len(statements[0].Args) != 1 {
			t.Fatalf("expected one lineup boundary statement with captured arguments, got %+v", statements)
		}
		stmt := statements[0]
		plan := explainQueryPlan(t, planDB, stmt.SQL, stmt.Args[0]...)
		const releaseSeek = "(type=? AND released_ts>?)"
		// Four release kinds and three playable deadlines.
		if strings.Count(plan, releaseSeek) != 7 || strings.Contains(plan, "USE TEMP B-TREE") {
			t.Fatalf("expected seven release range seeks without a sort:\n%s", plan)
		}
		steps, err := store.SQLiteStatementSteps(ctx, planDB, stmt.SQL, stmt.Args[0])
		if err != nil {
			t.Fatal(err)
		}
		return steps
	}
	small := measure()
	if _, err := db.ExecContext(ctx, `WITH RECURSIVE ids(i) AS (SELECT 3 UNION ALL SELECT i+1 FROM ids WHERE i<502)
		INSERT INTO catalog_titles(key,type,released_ts,browsable)
		SELECT ?+i,'movie',?,i%2 FROM ids`, core.MovieKey(0), first.Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if large := measure(); large > small {
		t.Fatalf("SQLite lineup boundary steps grew from %d to %d with 500 later movies", small, large)
	}
}

var lineupBoundaryEvaluations atomic.Int64

func init() {
	sqlite.MustRegisterScalarFunction("ether_test_lineup_boundary", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		lineupBoundaryEvaluations.Add(1)
		return args[0], nil
	})
}

func TestNextLineupBoundarySQLiteEvaluatesEachCandidateOnce(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("counts evaluations with a SQLite function")
	}
	t.Cleanup(c.Close)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	first := now.Add(time.Minute)
	candidates := []any{first.Add(time.Minute).Unix(), nil, now.Unix(), now.Add(-time.Second).Unix(), first.Unix()}
	var boundaries titleUnionBoundaries
	for _, candidate := range candidates {
		boundaries.add("SELECT (SELECT ether_test_lineup_boundary(?)) AS boundary", candidate)
	}
	lineupBoundaryEvaluations.Store(0)
	got, err := c.nextBrowseBoundary(t.Context(), now, boundaries)
	if err != nil || !got.Equal(first) {
		t.Fatalf("lineup boundary = %v, err %v, want %v", got, err, first)
	}
	if calls := lineupBoundaryEvaluations.Load(); calls != int64(len(candidates)) {
		t.Fatalf("SQLite evaluated %d scalar candidates, want %d", calls, len(candidates))
	}
}

func TestNextBrowseBoundaryKeepsDigitalFallbackPolicy(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	ctx := t.Context()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cutoff := homeReleaseCutoff(now)
	withHome, undated, unchecked, missing := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(4)
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,released_ts,browsable)
		VALUES(?,'movie',?,0),(?,'movie',?,1),(?,'movie',?,0),(?,'movie',?,1)`,
		withHome, cutoff, undated, cutoff+5, unchecked, cutoff+8, missing, cutoff+11); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_home_release(key,checked,earliest_ts)
		VALUES(?,1,?),(?,1,0),(?,0,?)`, withHome, now.Unix()+60, undated, unchecked, now.Unix()+30); err != nil {
		t.Fatal(err)
	}
	availability := config.Availability{Mode: config.ModeDigital}
	for _, step := range []struct{ at, want time.Duration }{
		{0, 6 * time.Second},
		{6 * time.Second, 9 * time.Second},
		{9 * time.Second, 12 * time.Second},
		{12 * time.Second, time.Minute},
	} {
		got, err := c.NextBrowseBoundary(ctx, now.Add(step.at), availability, false)
		if want := now.Add(step.want); err != nil || !got.Equal(want) {
			t.Fatalf("digital boundary at +%s = %v, err %v, want %v", step.at, got, err, want)
		}
	}
	if store.DialectOf(c.db) == store.SQLite {
		// A small-host request in the same second retains its conservative deadline.
		smallHost := core.WithSmallHostHomeRead(ctx)
		got, err := c.NextBrowseBoundary(smallHost, now, availability, false)
		if want := now.Add(time.Second); err != nil || !got.Equal(want) {
			t.Fatalf("small-host digital boundary = %v, err %v, want %v", got, err, want)
		}
		got, err = c.NextBrowseBoundary(ctx, now, availability, false)
		if want := now.Add(6 * time.Second); err != nil || !got.Equal(want) {
			t.Fatalf("regular digital boundary after small-host read = %v, err %v, want %v", got, err, want)
		}
		missing := map[string]bool{}
		for _, name := range newTitleIndexes {
			missing[name] = true
		}
		c.titleIndexesMissing.Store(&missing)
		got, err = c.NextLineupBoundary(smallHost, now, availability)
		if want := now.Add(6 * time.Second); err != nil || !got.Equal(want) {
			t.Fatalf("digital boundary while the title indexes are missing = %v, err %v, want %v", got, err, want)
		}
	}
}
