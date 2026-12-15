package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// On SQLite, library collage posters follow the popularity rank once it is
// built:
// popularity as of the last rebuild, ties in key order. Everything else
// (browsable, adult, the poster itself) is current.
func TestLibraryPostersFollowRank(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) == store.Postgres {
		t.Skip("PostgreSQL keeps today's query")
	}
	ctx := context.Background()
	rel := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	var titles []core.Title
	for i := int64(1); i <= 30; i++ {
		titles = append(titles, core.Title{Key: core.MovieKey(i), Type: core.TypeMovie, Title: fmt.Sprint("M", i), Released: rel, Popularity: float64(i), PosterPath: fmt.Sprintf("/m%d.jpg", i)})
	}
	// More popular than every movie: a show, an adult movie, a hidden
	// movie and a movie without a poster.
	titles = append(titles,
		core.Title{Key: core.ShowKey(1), Type: core.TypeShow, Title: "S", Released: rel, Popularity: 500, PosterPath: "/s.jpg"},
		core.Title{Key: core.MovieKey(101), Type: core.TypeMovie, Title: "Adult", Released: rel, Popularity: 400, PosterPath: "/a.jpg"},
		core.Title{Key: core.MovieKey(102), Type: core.TypeMovie, Title: "Hidden", Released: rel, Popularity: 300, PosterPath: "/h.jpg"},
		core.Title{Key: core.MovieKey(103), Type: core.TypeMovie, Title: "Bare", Released: rel, Popularity: 200},
	)
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE catalog_titles SET adult=1 WHERE key=?`, int64(core.MovieKey(101)))
	exec(`UPDATE catalog_titles SET browsable=0 WHERE key=?`, int64(core.MovieKey(102)))
	posters := func() []int64 {
		t.Helper()
		got, err := c.LibraryPosters(ctx, core.TypeMovie, 16)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]int64, 0, len(got))
		for _, p := range got {
			if p.Type != core.TypeMovie || p.PosterPath == "" {
				t.Fatalf("poster %+v", p)
			}
			out = append(out, int64(p.Key))
		}
		return out
	}
	byPopularity := func() []int64 {
		t.Helper()
		rows, err := c.db.QueryContext(ctx, `SELECT key FROM catalog_titles WHERE type='movie' AND browsable=1 AND adult=0 AND poster<>'' ORDER BY popularity DESC, key ASC LIMIT 16`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var k int64
			if err := rows.Scan(&k); err != nil {
				t.Fatal(err)
			}
			out = append(out, k)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	checkPlan := func(label string) {
		t.Helper()
		rows, err := c.db.QueryContext(ctx, `EXPLAIN QUERY PLAN `+postersByRank, string(core.TypeMovie), 16)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
		rankIndex := false
		titlePK := false
		for _, d := range plan {
			if strings.Contains(d, "TEMP B-TREE") {
				t.Fatalf("%s: plan sorts: %q", label, plan)
			}
			if strings.Contains(d, "SCAN ") {
				t.Fatalf("%s: plan scans: %q", label, plan)
			}
			if strings.Contains(d, "catalog_rank_") && strings.Contains(d, "COVERING INDEX") && strings.Contains(d, "_pop") {
				rankIndex = true
			}
			if strings.Contains(d, "SEARCH t USING INTEGER PRIMARY KEY") {
				titlePK = true
			}
			if strings.Contains(d, "SEARCH t USING") && !strings.Contains(d, "INTEGER PRIMARY KEY") {
				t.Fatalf("%s: plan uses non-PK index on catalog_titles: %q", label, plan)
			}
		}
		if !rankIndex {
			t.Fatalf("%s: plan does not walk a rank _pop covering index: %q", label, plan)
		}
		if !titlePK {
			t.Fatalf("%s: plan does not probe catalog_titles by INTEGER PRIMARY KEY: %q", label, plan)
		}
	}
	movies := func(ids ...int64) []int64 {
		out := make([]int64, len(ids))
		for i, id := range ids {
			out[i] = int64(core.MovieKey(id))
		}
		return out
	}
	top := movies(30, 29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16, 15)
	check := func(label string, want []int64) {
		t.Helper()
		if got := posters(); !slices.Equal(got, want) {
			t.Fatalf("%s:\n got %v\nwant %v", label, got, want)
		}
	}

	// Before the rank is built: today's popularity.
	c.rankReady.Store(false)
	check("before the rank", byPopularity())
	rebuild := func() {
		t.Helper()
		if _, err := c.RebuildRank(ctx); err != nil {
			t.Fatal(err)
		}
	}
	rebuild()
	if !c.rankReady.Load() {
		t.Fatal("rank not ready after a rebuild")
	}
	// Pre-swap plan: unary plus must keep catalog_titles on INTEGER PRIMARY KEY
	// instead of probing catalog_titles_browse_warm before ANALYZE.
	checkPlan("pre-swap")
	// The state this read is for: popularity has left the title indexes.
	if err := c.ReplacePopularityIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	// Distinct popularity, fresh rank: the same top 16 as today's order,
	// without the adult, hidden or posterless titles or the show.
	check("fresh rank", top)
	if want := byPopularity(); !slices.Equal(top, want) {
		t.Fatalf("fixture: popularity order %v", want)
	}
	// A popularity change waits for the next rebuild when rankReady is true,
	// while the rankReady=false fallback reads live popularity order.
	exec(`UPDATE catalog_titles SET popularity=1000 WHERE key=?`, int64(core.MovieKey(1)))
	check("popularity changed", top)
	c.rankReady.Store(false)
	check("rankReady fallback", byPopularity())
	c.rankReady.Store(true)
	check("rankReady restored", top)
	// A title stored after the build enters at its popularity; a deleted
	// one leaves at once.
	if err := c.upsertMany(ctx, []core.Title{{Key: core.MovieKey(200), Type: core.TypeMovie, Title: "New", Released: rel, Popularity: 600, PosterPath: "/n.jpg"}}, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	check("inserted", movies(200, 30, 29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16))
	exec(`DELETE FROM catalog_titles WHERE key=?`, int64(core.MovieKey(30)))
	check("deleted", movies(200, 29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16, 15))
	rebuild()
	check("rebuilt", movies(1, 200, 29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16))

	// Posters, visibility and adult flags count at once.
	exec(`UPDATE catalog_titles SET poster='' WHERE key=?`, int64(core.MovieKey(29)))
	exec(`UPDATE catalog_titles SET poster='/b.jpg' WHERE key=?`, int64(core.MovieKey(103)))
	exec(`UPDATE catalog_titles SET poster='/m26-v2.jpg' WHERE key=?`, int64(core.MovieKey(26)))
	exec(`UPDATE catalog_titles SET browsable=0 WHERE key=?`, int64(core.MovieKey(28)))
	exec(`UPDATE catalog_titles SET adult=1 WHERE key=?`, int64(core.MovieKey(27)))
	exec(`UPDATE catalog_titles SET browsable=1 WHERE key=?`, int64(core.MovieKey(102)))
	exec(`UPDATE catalog_titles SET adult=0 WHERE key=?`, int64(core.MovieKey(101)))
	check("changed at once", movies(1, 200, 101, 102, 103, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16))
	gotWithUpdatedPoster, err := c.LibraryPosters(ctx, core.TypeMovie, 6)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotWithUpdatedPoster) != 6 || gotWithUpdatedPoster[5].Key != core.MovieKey(26) || gotWithUpdatedPoster[5].PosterPath != "/m26-v2.jpg" {
		t.Fatalf("updated poster / limit=6: %+v", gotWithUpdatedPoster)
	}
	// Restore adult=1 on 101 so ties expectation below matches the remaining movies.
	exec(`UPDATE catalog_titles SET adult=1 WHERE key=?`, int64(core.MovieKey(101)))

	// Shows read their own type partition independently.
	shows, err := c.LibraryPosters(ctx, core.TypeShow, 16)
	if err != nil {
		t.Fatal(err)
	}
	if len(shows) != 1 || shows[0].Key != core.ShowKey(1) || shows[0].PosterPath != "/s.jpg" {
		t.Fatalf("show posters: %+v", shows)
	}

	// Equal popularity: key order.
	exec(`UPDATE catalog_titles SET popularity=50 WHERE key IN (?,?,?)`, int64(core.MovieKey(26)), int64(core.MovieKey(14)), int64(core.MovieKey(20)))
	rebuild()
	ties := movies(1, 200, 102, 103, 14, 20, 26, 25, 24, 23, 22, 21, 19, 18, 17, 16)
	check("ties", ties)

	// While a rebuild fills the idle copy, reads keep the live one, and writes
	// (insert, delete) meanwhile show at once and survive the swap.
	duringWant := movies(300, 1, 200, 102, 103, 14, 20, 26, 24, 23, 22, 21, 19, 18, 17, 16)
	rankBuildHook = func() {
		check("during a rebuild", ties)
		if err := c.upsertMany(ctx, []core.Title{{Key: core.MovieKey(300), Type: core.TypeMovie, Title: "During", Released: rel, Popularity: 5000, PosterPath: "/d.jpg"}}, upsertOpts{browsable: true}); err != nil {
			t.Fatal(err)
		}
		exec(`DELETE FROM catalog_titles WHERE key=?`, int64(core.MovieKey(25)))
		check("stored during a rebuild", duringWant)
	}
	defer func() { rankBuildHook = nil }()
	rebuild()
	rankBuildHook = nil
	check("after that rebuild", duringWant)

	// The read walks a rank copy's _pop covering index, probes catalog_titles
	// by INTEGER PRIMARY KEY, and sorts nothing — post-swap, after ANALYZE,
	// and even when zero posters remain (so +t.adult=0 keeps SQLite off the
	// empty catalog_titles_artwork_poster partial index).
	checkPlan("post-swap")
	exec(`ANALYZE`)
	checkPlan("post-swap analyzed")
	exec(`UPDATE catalog_titles SET poster=''`)
	exec(`ANALYZE`)
	checkPlan("post-swap zero posters analyzed")
	if got := posters(); len(got) != 0 {
		t.Fatalf("zero posters: got %v", got)
	}
}
