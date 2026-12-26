package collections_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The scoped Collections tab total is read from the maintained scope counts
// and corrected over the catalogue tally's exceptions. Every write the
// triggers follow must keep it equal to the collections the tab lists.
func TestScopedCollectionTotalFollowsWrites(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cat, err := catalog.New(db, nil, config.Catalog{Language: "en-US", Region: "US"}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collections.New(db, cat, slog.Default(), collections.WithLiveTTL(0)); err != nil {
		t.Fatal(err)
	}
	past := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	future := time.Now().Add(30 * 24 * time.Hour)
	for _, title := range []core.Title{
		{Key: core.MovieKey(1), Type: core.TypeMovie, IDs: core.IDs{TMDB: 1}, Title: "Released", Released: past},
		{Key: core.MovieKey(2), Type: core.TypeMovie, IDs: core.IDs{TMDB: 2}, Title: "Also Released", Released: past},
		{Key: core.MovieKey(3), Type: core.TypeMovie, IDs: core.IDs{TMDB: 3}, Title: "Coming Soon", Released: future},
		{Key: core.ShowKey(4), Type: core.TypeShow, IDs: core.IDs{TMDB: 4}, Title: "A Show", Released: past},
	} {
		if err := cat.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// PostgreSQL folds the maintained tables after commit; reads stay exact
	// through the pending correction, but the tables are folded to edit them.
	fold := func() {
		t.Helper()
		if err := cat.FoldCommittedCounters(ctx); err != nil {
			t.Fatal(err)
		}
	}
	const viewer, other = 7, 8
	exec(`INSERT INTO collections_specs(id,owner_user_id,spec_json,browse_mode,browse_type,last_built_at,build_hash) VALUES
		(1,0,'{}',1,'movie',1,'b'),(2,0,'{}',1,'movie',1,'b'),(3,0,'{}',1,'movie',1,'b'),(4,0,'{}',1,'mixed',1,'b'),
		(5,0,'{}',1,'movie',1,'b'),(6,?,'{}',1,'movie',1,'b'),(7,?,'{}',1,'movie',1,'b'),(8,0,'{}',1,'movie',0,''),
		(9,0,'{}',1,'show',1,'b')`, viewer, other)
	exec(`INSERT INTO collections_members(spec_id,pos,key,shared) VALUES
		(1,0,?,1),(2,0,?,0),(3,0,?,1),(4,0,?,1),(4,1,?,1),(5,0,?,1),(5,1,?,1),(6,0,?,1),(7,0,?,1),(8,0,?,1),(9,0,?,1)`,
		core.MovieKey(1), core.MovieKey(1), core.MovieKey(3), core.ShowKey(4), core.MovieKey(2),
		core.MovieKey(3), core.MovieKey(2), core.MovieKey(1), core.MovieKey(1), core.MovieKey(1), core.ShowKey(4))
	filter := core.Filter{Type: core.TypeMovie, LocalOnly: true}
	total := func(owner int64, listed bool) int {
		t.Helper()
		selection, err := cat.ScopedOwnedCollectionSelection(ctx, owner, core.TypeMovie, filter)
		if err != nil {
			t.Fatal(err)
		}
		ids, n, err := selection.Page(ctx, nil, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		if listed && len(ids) != n {
			t.Fatalf("owner %d: page lists %d collections %v, total says %d", owner, len(ids), ids, n)
		}
		return n
	}
	check := func(step string, owner int64, want int) {
		t.Helper()
		if got := total(owner, true); got != want {
			t.Fatalf("%s: owner %d total=%d, want %d", step, owner, got, want)
		}
	}
	// 1 (shared released), 4 (mixed, a released movie), 5 (a released movie
	// beside an unreleased one), and the viewer's own 6. Not 2 (unshared), 3
	// (only an unreleased movie), 7 (another viewer's), 8 (unbuilt), 9 (series).
	check("seeded", viewer, 4)
	check("seeded", 0, 3)

	// The counts are read, not recounted: a wrong maintained count shows.
	fold()
	exec(`UPDATE collections_scope_totals SET n=n+100 WHERE owner_user_id=0 AND browse_type='movie' AND member_type='movie'`)
	if got := total(0, false); got != 103 {
		t.Fatalf("total=%d after adding 100 to the maintained count, want 103", got)
	}
	exec(`UPDATE collections_scope_totals SET n=n-100 WHERE owner_user_id=0 AND browse_type='movie' AND member_type='movie'`)

	exec(`UPDATE collections_members SET shared=1 WHERE spec_id=2`)
	check("shared", viewer, 5)
	exec(`UPDATE catalog_titles SET browsable=0 WHERE key=?`, core.MovieKey(2))
	check("unbrowsable member", viewer, 3) // 4 and 5 lose their only released movie
	exec(`UPDATE catalog_titles SET browsable=1 WHERE key=?`, core.MovieKey(2))
	check("browsable again", viewer, 5)
	// The coming-soon movie releases: 3 enters the tab. It is a tally
	// exception until an hour has passed, then counted from the projection.
	exec(`UPDATE catalog_titles SET released_ts=? WHERE key=?`, time.Now().Add(-10*time.Minute).Unix(), core.MovieKey(3))
	check("just released", viewer, 6)
	exec(`UPDATE catalog_titles SET released_ts=? WHERE key=?`, past.Unix(), core.MovieKey(3))
	check("released", viewer, 6)
	exec(`UPDATE collections_specs SET owner_user_id=? WHERE id=7`, viewer)
	check("handed to the viewer", viewer, 7)
	exec(`UPDATE collections_specs SET last_built_at=1,build_hash='b' WHERE id=8`)
	check("built", viewer, 8)
	exec(`DELETE FROM collections_members WHERE spec_id=1`)
	check("emptied", viewer, 7)
	exec(`DELETE FROM collections_specs WHERE id=6`)
	check("deleted", viewer, 6)
	exec(`DELETE FROM catalog_titles WHERE key=?`, core.MovieKey(2))
	check("title deleted", viewer, 5) // 4 keeps only its series member
	fold()
	var rows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM collections_scope_totals WHERE owner_user_id=?`, other).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("the other viewer kept %d count rows (err %v)", rows, err)
	}
}

// A series library whose date fallback admits only aired series reads its
// Collections tab total from the aired column of the scope projection, which
// follows catalog_show_aired as episodes and air dates are written.
func TestScopedCollectionTotalFollowsSeriesAiring(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cat, err := catalog.New(db, nil, config.Catalog{Language: "en-US", Region: "US"}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collections.New(db, cat, slog.Default(), collections.WithLiveTTL(0)); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	past := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	future := now.Add(30 * 24 * time.Hour)
	show := func(id int64) core.Title {
		return core.Title{Key: core.ShowKey(id), Type: core.TypeShow, IDs: core.IDs{TMDB: id}, Title: "Series", Released: past}
	}
	episode := func(id int64, at time.Time) core.Title {
		return core.Title{Key: core.EpisodeKey(id, 1, 1), Type: core.TypeEpisode, ShowKey: core.ShowKey(id), Season: 1, Episode: 1, Released: at}
	}
	for _, title := range []core.Title{show(1), episode(1, past), show(2), show(3), episode(3, future)} {
		if err := cat.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// PostgreSQL folds the maintained tables after commit; reads stay exact
	// through the pending correction, but the tables are folded to edit them.
	fold := func() {
		t.Helper()
		if err := cat.FoldCommittedCounters(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// The gate's premiere evidence; this package does not install it.
	exec(`CREATE TABLE IF NOT EXISTS availability_releases(rating_key BIGINT NOT NULL, state TEXT NOT NULL)`)
	exec(`INSERT INTO collections_specs(id,owner_user_id,spec_json,browse_mode,browse_type,last_built_at,build_hash) VALUES
		(1,0,'{}',1,'show',1,'b'),(2,0,'{}',1,'show',1,'b'),(3,0,'{}',1,'show',1,'b'),(4,0,'{}',1,'show',1,'b')`)
	exec(`INSERT INTO collections_members(spec_id,pos,key,shared) VALUES (1,0,?,1),(2,0,?,1),(3,0,?,1),(4,0,?,1),(4,1,?,1)`,
		core.ShowKey(1), core.ShowKey(2), core.ShowKey(3), core.ShowKey(2), core.ShowKey(3))
	filter := core.Filter{Type: core.TypeShow, LocalOnly: true, GateShowAired: true, GateNow: now.Unix(), ShowGateCutoff: now.Add(-24 * time.Hour).Unix()}
	total := func(listed bool) int {
		t.Helper()
		selection, err := cat.ScopedOwnedCollectionSelection(ctx, 0, core.TypeShow, filter)
		if err != nil {
			t.Fatal(err)
		}
		ids, n, err := selection.Page(ctx, nil, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		if listed && len(ids) != n {
			t.Fatalf("page lists %d collections %v, total says %d", len(ids), ids, n)
		}
		return n
	}
	check := func(step string, want int) {
		t.Helper()
		if got := total(true); got != want {
			t.Fatalf("%s: total=%d, want %d", step, got, want)
		}
	}
	// Only the first series has aired: 1.
	check("seeded", 1)
	fold()
	exec(`UPDATE collections_scope_totals SET n=n+100 WHERE owner_user_id=0 AND browse_type='show' AND member_type='aired_show'`)
	if got := total(false); got != 101 {
		t.Fatalf("total=%d after adding 100 to the maintained aired count, want 101", got)
	}
	exec(`UPDATE collections_scope_totals SET n=n-100 WHERE owner_user_id=0 AND browse_type='show' AND member_type='aired_show'`)
	if err := cat.UpsertTitle(ctx, episode(2, past), true); err != nil {
		t.Fatal(err)
	}
	check("second series aired", 3) // 1, 2 and 4
	exec(`UPDATE catalog_titles SET released_ts=? WHERE key=?`, past.Unix(), core.EpisodeKey(3, 1, 1))
	check("third series aired", 4)
	exec(`DELETE FROM catalog_titles WHERE key=?`, core.EpisodeKey(1, 1, 1))
	check("first series lost its episode", 3)
	exec(`UPDATE catalog_titles SET last_air_ts=? WHERE key=?`, past.Unix(), core.ShowKey(1))
	check("first series has a last air date", 4)
	exec(`UPDATE catalog_titles SET released_ts=? WHERE key=?`, now.Add(-time.Hour/2).Unix(), core.EpisodeKey(2, 1, 1))
	check("an episode moved into the last hour", 4)
	exec(`UPDATE catalog_titles SET released_ts=? WHERE key=?`, future.Unix(), core.EpisodeKey(2, 1, 1))
	check("second series no longer aired", 3) // 4 keeps the third series
	fold()
	var stale int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_show_aired a JOIN catalog_show_aired_source s ON s.key=a.key WHERE a.aired_at IS DISTINCT FROM s.aired_at`).Scan(&stale); err != nil || stale != 0 {
		t.Fatalf("%d series hold a stale airing (err %v)", stale, err)
	}
}
