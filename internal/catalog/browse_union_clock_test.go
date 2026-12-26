package catalog

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestTitleUnionCalendarGateSeeksReleaseRanges(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	ctx := t.Context()
	for i, row := range []struct {
		release                 int64
		browsable, adult, epoch int
	}{
		{release: -1, browsable: 1}, // Exactly at the initial cutoff.
		{release: 0, browsable: 1},  // Unknown release date.
		{release: 0, adult: 1, epoch: 1},
		{release: 1},
		{release: 2, browsable: 1},
	} {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,released_ts,browsable,adult,release_epoch)
			VALUES(?,'movie',?,?,?,?)`, core.MovieKey(int64(i+1)), row.release, row.browsable, row.adult, row.epoch); err != nil {
			t.Fatal(err)
		}
	}

	const movieLag = 31
	key := titleUnionCountKey{scope: "calendar"}
	for _, step := range []struct {
		at, want, queries int64
	}{
		{30, 32, 1}, // Search-only movie releases first.
		{31, 32, 0}, // The cached boundary is still valid.
		{32, 33, 1}, // Browsable movie supplies the next boundary.
		{33, 0, 1},
		{34, 0, 0},
	} {
		filters := []core.Filter{{GatePolicy: "test", MovieGateCutoff: step.at - movieLag, ShowGateCutoff: step.at - 60, GateShowAired: true}}
		clock := c.titleUnionClock(ctx, filters, config.Catalog{}, time.Unix(step.at, 0), core.SortTitle, core.TitleBrowseRank{})
		request, stats := store.WithQueryStats(ctx)
		got, err := c.titleUnionBoundary(request, key, clock.at, clock.membership, nil)
		if err != nil || got != step.want || stats.Queries() != step.queries {
			t.Fatalf("at %d: boundary=%d queries=%d err=%v, want boundary=%d queries=%d", step.at, got, stats.Queries(), err, step.want, step.queries)
		}
		if step.at == 30 && store.DialectOf(c.db) == store.SQLite {
			statements := stats.Statements()
			if len(statements) != 1 {
				t.Fatalf("expected one boundary statement, got %v", statements)
			}
			plan := explainQueryPlan(t, c.db, statements[0].SQL, clock.membership.args...)
			const rangeSeek = "(type=? AND released_ts>?)"
			// Movie, show, episode and season.
			if strings.Count(plan, rangeSeek) != 4 || strings.Contains(plan, "USE TEMP B-TREE") {
				t.Fatalf("expected four release range seeks without a sort:\n%s", plan)
			}
		}
	}
}

func TestTitleUnionCalendarGateKeepsDigitalFallbackCandidates(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	ctx := t.Context()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	cutoff := homeReleaseCutoff(now)
	withHomeDate, withoutHomeDate := core.MovieKey(1), core.MovieKey(2)
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,released_ts,browsable)
		VALUES(?,'movie',?,0),(?,'movie',?,1)`, withHomeDate, cutoff, withoutHomeDate, cutoff+5); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_home_release(key,checked,earliest_ts)
		VALUES(?,1,?),(?,1,0)`, withHomeDate, now.Unix()+60, withoutHomeDate); err != nil {
		t.Fatal(err)
	}
	filters := []core.Filter{{Type: core.TypeMovie}}
	cfg := config.Catalog{ReleaseMode: config.ModeDigital}
	clock := c.titleUnionClock(ctx, filters, cfg, now, core.SortTitle, core.TitleBrowseRank{})
	if got, err := c.titleUnionBoundary(ctx, titleUnionCountKey{scope: "digital"}, clock.at, clock.membership, nil); err != nil || got != now.Unix()+6 {
		t.Fatalf("digital fallback boundary = %d, err %v, want %d", got, err, now.Unix()+6)
	}
	if store.DialectOf(c.db) == store.SQLite {
		request := core.WithSmallHostHomeRead(ctx)
		clock = c.titleUnionClock(request, filters, cfg, now, core.SortTitle, core.TitleBrowseRank{})
		if got, err := c.titleUnionBoundary(request, titleUnionCountKey{scope: "digital small host"}, clock.at, clock.membership, nil); err != nil || got != now.Unix()+1 {
			t.Fatalf("small-host digital fallback boundary = %d, err %v, want %d", got, err, now.Unix()+1)
		}
	}
}
