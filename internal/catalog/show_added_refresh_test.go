package catalog

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestShowAddedRefreshKeepsSameSecondOpen(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	now := time.Date(2090, 1, 1, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	aired := now.Unix()
	setShowAddedTestCursor(t, c, aired-1, math.MaxInt64)
	insert := func(id int64, episodes int) {
		t.Helper()
		show := core.ShowKey(id)
		showAddedTestExec(t, c, `INSERT INTO catalog_titles(key,type,title,released_ts) VALUES(?,'show','Series',?)`, show, aired-60)
		showAddedTestExec(t, c, `INSERT INTO catalog_titles(key,type,title,show_key,season,released_ts) VALUES(?,'season','Season',?,1,?)`, core.SeasonKey(id, 1), show, aired)
		for ep := 1; ep <= episodes; ep++ {
			showAddedTestExec(t, c, `INSERT INTO catalog_titles(key,type,title,show_key,season,episode,released_ts) VALUES(?,'episode','Episode',?,1,?,?)`, core.EpisodeKey(id, 1, ep), show, ep, aired)
		}
	}
	checkDates := func(id int64) {
		t.Helper()
		var show, season, premiere int64
		if err := c.db.QueryRowContext(ctx, `SELECT sh.show_added_ts,se.season_added_ts,se.season_premiere_ts
			FROM catalog_titles sh CROSS JOIN catalog_titles se WHERE sh.key=? AND se.key=?`, core.ShowKey(id), core.SeasonKey(id, 1)).Scan(&show, &season, &premiere); err != nil {
			t.Fatal(err)
		}
		if show != aired || season != aired || premiere != aired {
			t.Fatalf("series %d dates: show %d, season %d, premiere %d, want %d", id, show, season, premiere, aired)
		}
	}

	insert(2, 2)
	stats := runShowAddedTestRefresh(t, c, false)
	checkDates(2)
	checkShowAddedTestCursor(t, c, aired, math.MaxInt64)
	checkShowAddedTestUpdates(t, stats, 2, 1)

	// Poll both before and after the clock leaves the exhausted second.
	for _, clock := range []time.Time{now, now.Add(time.Second)} {
		now = clock
		stats = runShowAddedTestRefresh(t, c, false)
		checkShowAddedTestUpdates(t, stats, 0, 0)
		if got := stats.WriteTransactions(); got != 0 {
			t.Fatalf("replaying projected airings opened %d write transactions", got)
		}
	}
	now = time.Unix(aired, 0)
	// A write whose projection clock predates the airing can add another
	// title at the boundary on either side of the keys already processed.
	insert(1, 1)
	insert(3, 1)
	insert(4, 0)
	stats = runShowAddedTestRefresh(t, c, false)
	checkDates(1)
	checkDates(3)
	var seasonOnly int64
	if err := c.db.QueryRowContext(ctx, `SELECT season_added_ts FROM catalog_titles WHERE key=?`, core.SeasonKey(4, 1)).Scan(&seasonOnly); err != nil || seasonOnly != aired {
		t.Fatalf("season without episodes: added %d, want %d, err %v", seasonOnly, aired, err)
	}
	checkShowAddedTestCursor(t, c, aired, math.MaxInt64)
	checkShowAddedTestUpdates(t, stats, 5, 0)
	stats = runShowAddedTestRefresh(t, c, false)
	checkShowAddedTestUpdates(t, stats, 0, 0)
	if got := stats.WriteTransactions(); got != 0 {
		t.Fatalf("replaying late rows opened %d write transactions", got)
	}
}

func TestShowAddedRefreshKeepsBoundedCursorOrder(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	now := time.Date(2090, 2, 1, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	aired := now.Unix() - 1
	setShowAddedTestCursor(t, c, aired-1, math.MaxInt64)
	show := core.ShowKey(1)
	season := core.SeasonKey(1, 1)
	showAddedTestExec(t, c, `INSERT INTO catalog_titles(key,type,title,released_ts) VALUES(?,'show','Series',?)`, show, aired-60)
	showAddedTestExec(t, c, `INSERT INTO catalog_titles(key,type,title,show_key,season,released_ts) VALUES(?,'season','Season',?,1,?)`, season, show, aired)
	keys := []core.RatingKey{season}
	for ep := 1; ep <= 17; ep++ {
		key := core.EpisodeKey(1, 1, ep)
		keys = append(keys, key)
		showAddedTestExec(t, c, `INSERT INTO catalog_titles(key,type,title,show_key,season,episode,released_ts) VALUES(?,'episode','Episode',?,1,?,?)`, key, show, ep, aired)
	}
	slices.Sort(keys)
	stats := runShowAddedTestRefresh(t, c, true)
	checkShowAddedTestCursor(t, c, aired, int64(keys[len(keys)-16]))
	checkShowAddedTestUpdates(t, stats, 2, 1)

	// The next page still advances the cursor even though the first page
	// projected all these releases onto the same show and season.
	stats = runShowAddedTestRefresh(t, c, false)
	checkShowAddedTestCursor(t, c, now.Unix(), math.MaxInt64)
	checkShowAddedTestUpdates(t, stats, 0, 1)
}

func TestShowAddedRefreshRechecksStaleWindow(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	now := time.Date(2090, 3, 1, 0, 0, 0, 0, time.UTC)
	aired := now.Unix()
	setShowAddedTestCursor(t, c, aired-5, math.MaxInt64)
	show := core.ShowKey(1)
	showAddedTestExec(t, c, `INSERT INTO catalog_titles(key,type,title,released_ts) VALUES(?,'show','Series',?)`, show, aired-60)
	showAddedTestExec(t, c, `INSERT INTO catalog_titles(key,type,title,show_key,season,episode,released_ts) VALUES(?,'episode','Episode',?,1,1,?)`, core.EpisodeKey(1, 1, 1), show, aired)
	probe := true
	c.SetNow(func() time.Time {
		if probe {
			probe = false
			return now
		}
		return now.Add(-time.Second)
	})
	stats := runShowAddedTestRefresh(t, c, false)
	checkShowAddedTestUpdates(t, stats, 0, 0)
	checkShowAddedTestCursor(t, c, aired-5, math.MaxInt64)

	// An actual rollback across the saved cursor still rewinds it, and the
	// pending airing still gets its projection when the clock catches up.
	c.SetNow(func() time.Time { return now.Add(-10 * time.Second) })
	stats = runShowAddedTestRefresh(t, c, false)
	checkShowAddedTestUpdates(t, stats, 0, 1)
	checkShowAddedTestCursor(t, c, aired-10, math.MaxInt64)
	c.SetNow(func() time.Time { return now })
	stats = runShowAddedTestRefresh(t, c, false)
	checkShowAddedTestUpdates(t, stats, 1, 1)
	checkShowAddedTestCursor(t, c, aired, math.MaxInt64)
}

func showAddedTestExec(t *testing.T, c *Catalog, query string, args ...any) {
	t.Helper()
	if _, err := c.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func setShowAddedTestCursor(t *testing.T, c *Catalog, ts, key int64) {
	t.Helper()
	showAddedTestExec(t, c, `UPDATE catalog_show_added_cursor SET ts=?,episode_key=? WHERE id=1`, ts, key)
}

func checkShowAddedTestCursor(t *testing.T, c *Catalog, wantTS, wantKey int64) {
	t.Helper()
	var ts, key int64
	err := c.db.QueryRowContext(t.Context(), `SELECT ts,episode_key FROM catalog_show_added_cursor WHERE id=1`).Scan(&ts, &key)
	if err != nil || ts != wantTS || key != wantKey {
		t.Fatalf("cursor = (%d, %d), want (%d, %d), err %v", ts, key, wantTS, wantKey, err)
	}
}

func runShowAddedTestRefresh(t *testing.T, c *Catalog, wantMore bool) *store.QueryStats {
	t.Helper()
	ctx, stats := store.WithQueryStats(t.Context())
	if more, err := c.refreshShowAdded(ctx); err != nil || more != wantMore {
		t.Fatalf("refresh returned more = %t, err %v, want more = %t", more, err, wantMore)
	}
	return stats
}

func checkShowAddedTestUpdates(t *testing.T, stats *store.QueryStats, wantTitles, wantCursor int64) {
	t.Helper()
	var titles, cursor int64
	for _, stmt := range stats.Statements() {
		switch {
		case strings.HasPrefix(stmt.SQL, "UPDATE catalog_titles SET "):
			titles += stmt.Count
		case strings.HasPrefix(stmt.SQL, "UPDATE catalog_show_added_cursor SET "):
			cursor += stmt.Count
		}
	}
	if titles != wantTitles || cursor != wantCursor {
		t.Fatalf("title and cursor updates = (%d, %d), want (%d, %d)", titles, cursor, wantTitles, wantCursor)
	}
}
