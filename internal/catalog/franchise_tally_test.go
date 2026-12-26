package catalog

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresFranchiseMovesApplyCountsInKeyOrder(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL statement counter ordering")
	}
	ctx := t.Context()
	horizon := horizonOf(t, c)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	future, old, settled, unknown := core.MovieKey(101), core.MovieKey(102), core.MovieKey(103), core.MovieKey(104)
	exec(`INSERT INTO catalog_titles(key,type,title,sort_title,browsable,released_ts,collection_id) VALUES
 ( ?,'movie','Future','Future',1,?,10), ( ?,'movie','Old','Old',1,?,10),
 ( ?,'movie','Settled','Settled',1,?,20), ( ?,'movie','Unknown','Unknown',1,0,20)`,
		future, horizon+86400, old, horizon-86400, settled, horizon-86400, unknown)

	// Record the actual order in which the counter rows change. The
	// installed-function guard also requires the upsert to acquire new
	// and existing keys in this order, including zero-net moves.
	exec(`CREATE TABLE franchise_counter_trace (
 seq BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY, collection_id BIGINT NOT NULL);
 CREATE FUNCTION trace_franchise_counter() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN
  INSERT INTO franchise_counter_trace(collection_id) VALUES(NEW.collection_id);
  RETURN NULL;
 END $$;
 CREATE TRIGGER trace_franchise_counter AFTER INSERT OR UPDATE ON catalog_franchises
 FOR EACH ROW EXECUTE FUNCTION trace_franchise_counter()`)
	assert := func(order []int64, members, known [2]int) {
		t.Helper()
		rows, err := c.db.QueryContext(ctx, `SELECT collection_id FROM franchise_counter_trace ORDER BY seq`)
		if err != nil {
			t.Fatal(err)
		}
		var got []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			got = append(got, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, order) {
			t.Fatalf("counter writes %v, want %v", got, order)
		}
		exec("DELETE FROM franchise_counter_trace")
		for i, id := range []int64{10, 20} {
			var n, k int
			err := c.db.QueryRowContext(ctx, `SELECT f.member_count, f.known_count+COALESCE((
 SELECT SUM(d) FROM catalog_franchise_known_delta d WHERE d.collection_id=f.collection_id),0)
 FROM catalog_franchises f WHERE f.collection_id=?`, id).Scan(&n, &k)
			if err != nil || n != members[i] || k != known[i] {
				t.Fatalf("franchise %d members=%d known=%d (%v), want %d/%d", id, n, k, err, members[i], known[i])
			}
		}
	}

	exec("UPDATE catalog_titles SET collection_id=20 WHERE key=?", future)
	assert([]int64{10, 20}, [2]int{1, 3}, [2]int{1, 1})
	exec("UPDATE catalog_titles SET collection_id=10 WHERE key=?", settled)
	assert([]int64{10, 20}, [2]int{2, 2}, [2]int{2, 0})
	exec(`UPDATE catalog_titles SET collection_id=CASE WHEN key=? THEN 20 ELSE 10 END WHERE key IN (?,?)`, settled, settled, unknown)
	assert([]int64{10, 20}, [2]int{2, 2}, [2]int{1, 1})
	exec("UPDATE catalog_titles SET released_ts=? WHERE key=?", horizon-86400, unknown)
	assert([]int64{10}, [2]int{2, 2}, [2]int{2, 1})
}

func TestFranchiseTallyTriggersRebuildCursorAndFilters(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })

	released := now.Add(-48 * time.Hour).Unix()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	insertMovie := func(tmdbID, colID int64, colName, rating, country string, browsable, adult int) {
		key := core.MovieKey(tmdbID)
		exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,released_ts,browsable,adult,content_rating,enforcement_rating,collection_id,collection_name,poster,backdrop)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			int64(key), "movie", tmdbID, "Movie", "movie", released, browsable, adult, rating, rating, colID, colName, "/p.jpg", "/b.jpg")
		if country != "" {
			exec(`INSERT INTO catalog_countries(key,country) VALUES(?,?)`, int64(key), country)
		}
	}

	// Franchise 10: 3 movies (2 US PG-13, 1 JP R).
	insertMovie(101, 10, "Starlight Saga", "PG-13", "US", 1, 0)
	// After 1 movie, franchise must not count toward total (threshold is >= 2).
	if tot, err := c.FranchiseTotal(ctx); err != nil || tot != 0 {
		t.Fatalf("after 1 member: total=%d err=%v, want 0", tot, err)
	}
	insertMovie(102, 10, "Starlight Saga", "PG-13", "US", 1, 0)
	if tot, err := c.FranchiseTotal(ctx); err != nil || tot != 1 {
		t.Fatalf("after 2 members: total=%d err=%v, want 1", tot, err)
	}
	insertMovie(103, 10, "Starlight Saga", "R", "JP", 1, 0)

	// Franchise 20: 2 movies (both JP PG) — tied with Franchise 30.
	insertMovie(201, 20, "Kaze Chronicles", "PG", "JP", 1, 0)
	insertMovie(202, 20, "Kaze Chronicles", "PG", "JP", 1, 0)

	// Franchise 30: 2 movies with empty collection_name on titles, named only in catalog_collections.
	insertMovie(301, 30, "", "PG", "US", 1, 0)
	insertMovie(302, 30, "", "PG", "US", 1, 0)
	exec(`INSERT INTO catalog_collections(tmdb_id,name,summary,poster,backdrop,fetched_at) VALUES(30,'Nebula Collection','desc','/cp.jpg','/cb.jpg',?)`, now.Unix())

	// Non-browsable / adult movies must not push Franchise 40 over the threshold.
	insertMovie(401, 40, "Hidden", "PG", "US", 1, 0)
	insertMovie(402, 40, "Hidden", "PG", "US", 0, 0)
	insertMovie(403, 40, "Hidden", "PG", "US", 1, 1)

	if tot, err := c.FranchiseTotal(ctx); err != nil || tot != 3 {
		t.Fatalf("total=%d err=%v, want 3", tot, err)
	}

	art, err := c.FranchiseFallbackArt(ctx, core.Filter{Countries: []string{"US"}}, []int{10, 20})
	if want := [2]string{"/p.jpg", "/b.jpg"}; err != nil || len(art) != 1 || art[10] != want {
		t.Fatalf("franchise fallback art = %v, %v, want collection 10 with %v", art, err, want)
	}

	// Cursor paging across tied counts (20 and 30 both have member_count=2) must
	// return every franchise exactly once in (member_count DESC, collection_id ASC) order.
	var seen []int64
	afterCount, afterID := 0, 0
	for {
		batch, err := c.FranchisesCursor(ctx, afterCount, afterID, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(batch) == 0 {
			break
		}
		for _, col := range batch {
			seen = append(seen, col.Key.TMDB())
		}
		last := batch[len(batch)-1]
		afterCount, afterID = last.ChildCount, int(last.Key.TMDB())
	}
	if len(seen) != 3 || seen[0] != 10 || seen[1] != 20 || seen[2] != 30 {
		t.Fatalf("cursor order = %v, want [10 20 30]", seen)
	}

	// FTS search finds Franchise 30 via its catalog_collections.name fallback.
	found, err := c.FranchisesSearch(ctx, "nebula", 0, 0, 10)
	if err != nil || len(found) != 1 || found[0].Key.TMDB() != 30 || found[0].Title != "Nebula Collection" {
		t.Fatalf("search nebula = %+v err=%v", found, err)
	}

	// Country exclusion rule (same shape as production library filters): hide movies
	// whose country is not US. Franchise 20 (all JP) drops out; Franchise 10 keeps 2;
	// Franchise 30 keeps 2.
	countryRule := core.LibraryExclusion{
		Action:    "hide",
		MediaType: "movie",
		Match:     "all",
		Rules: []core.CollectionRule{
			{Field: "country", Op: "notIn", Value: json.RawMessage(`["US"]`)},
		},
	}
	counts, err := c.FranchiseVisibleCounts(ctx, core.Filter{
		Type:       core.TypeMovie,
		LocalOnly:  true,
		ExtraRules: []core.LibraryExclusion{countryRule},
	}, []int{10, 20, 30})
	if err != nil {
		t.Fatal(err)
	}
	if counts[10] != 2 || counts[20] != 0 || counts[30] != 2 {
		t.Fatalf("country-filtered counts = %v, want {10:2 30:2}", counts)
	}

	// Small-filter direct grouping returns the exact same set and counts.
	filtered := core.Filter{
		Type:       core.TypeMovie,
		LocalOnly:  true,
		ExtraRules: []core.LibraryExclusion{countryRule},
	}
	direct, hasMore, usedDirect, err := c.FranchisesInSmallFilter(ctx, filtered, "", 0, 10)
	if err != nil || !usedDirect || hasMore || len(direct) != 2 || direct[0].Key.TMDB() != 10 || direct[0].ChildCount != 2 || direct[1].Key.TMDB() != 30 || direct[1].ChildCount != 2 {
		t.Fatalf("FranchisesInSmallFilter = %+v hasMore=%v used=%v err=%v", direct, hasMore, usedDirect, err)
	}

	// Seek on raw franchise size, which can differ from its visible size.
	next, hasMore, usedDirect, err := c.FranchisesInSmallFilterAfter(ctx, filtered, "", 0, 10, 3, 10)
	if err != nil || !usedDirect || hasMore || len(next) != 1 || next[0].Key.TMDB() != 30 {
		t.Fatalf("FranchisesInSmallFilterAfter = %+v hasMore=%v used=%v err=%v", next, hasMore, usedDirect, err)
	}

	// The rank-ordered page counts the whole scope and opens only the requested bucket.
	page, total, err := c.FranchiseFilteredPage(ctx, filtered, 1, 1, 0, 0, true)
	if err != nil || total != 2 || len(page) != 1 || page[0].Key.TMDB() != 30 || page[0].ChildCount != 2 {
		t.Fatalf("filtered franchise page=%+v total=%d err=%v", page, total, err)
	}

	// Transition back down below threshold: marking movie 202 adult removes Franchise 20.
	exec(`UPDATE catalog_titles SET adult=1 WHERE key=?`, int64(core.MovieKey(202)))
	if tot, err := c.FranchiseTotal(ctx); err != nil || tot != 2 {
		t.Fatalf("after marking 202 adult: total=%d err=%v, want 2", tot, err)
	}

	// Wipe summary + count tables and verify RebuildLibraryCounts restores exact parity.
	exec(`DELETE FROM catalog_franchises`)
	exec(`DELETE FROM catalog_franchise_counts`)
	exec(`DELETE FROM catalog_franchise_counts_delta`)
	if err := RebuildLibraryCounts(ctx, db, c.now()); err != nil {
		t.Fatal(err)
	}
	if tot, err := c.FranchiseTotal(ctx); err != nil || tot != 2 {
		t.Fatalf("after rebuild: total=%d err=%v, want 2", tot, err)
	}
	rebuilt, err := c.FranchisesPage(ctx, 0, 10)
	if err != nil || len(rebuilt) != 2 || rebuilt[0].Key.TMDB() != 10 || rebuilt[1].Key.TMDB() != 30 {
		t.Fatalf("rebuilt page = %+v err=%v", rebuilt, err)
	}
}

// A plain library's franchise total is read from the franchise tally and
// the known-release counts, corrected over the franchises holding a title
// the tally re-checks. Every write keeps it equal to proving each franchise.
func TestFranchiseFilteredTotalFollowsWrites(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	c.SetNow(func() time.Time { return now })
	released, upcoming := now.Add(-48*time.Hour).Unix(), now.Add(48*time.Hour).Unix()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	movie := func(tmdbID, colID, at int64) {
		exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,released_ts,browsable,adult,collection_id,collection_name)
			VALUES(?,'movie',?,'Movie','movie',?,1,0,?,'Saga')`, int64(core.MovieKey(tmdbID)), tmdbID, at, colID)
	}
	filter := core.Filter{Type: core.TypeMovie, LocalOnly: true}
	// Every other step folds the deltas, so reads see both.
	folded := false
	check := func(step string) {
		t.Helper()
		where, args, err := c.franchiseMemberWhere(ctx, filter)
		if err != nil {
			t.Fatal(err)
		}
		var want int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_franchises f WHERE f.member_count>=2 AND EXISTS (
			SELECT 1 FROM catalog_titles t WHERE t.collection_id=f.collection_id AND `+where+`)`, args...).Scan(&want); err != nil {
			t.Fatal(err)
		}
		got, ok, err := c.franchiseFilteredTotal(ctx, filter, where, args)
		if err != nil || !ok {
			t.Fatalf("%s: maintained total unavailable (ok=%v err=%v)", step, ok, err)
		}
		if got != want {
			t.Fatalf("%s: total=%d, proving each franchise gives %d", step, got, want)
		}
		_, paged, err := c.FranchiseFilteredPage(ctx, filter, 0, 10, 0, 0, true)
		if err != nil || paged != want {
			t.Fatalf("%s: page total=%d err=%v, want %d", step, paged, err, want)
		}
		// known_count and the unfolded delta rows count the tally members:
		// known, not pending. Folding moves the rows into known_count.
		var stale, orphans int
		if err := db.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM catalog_franchises f WHERE known_count+COALESCE((SELECT SUM(d) FROM catalog_franchise_known_delta k
			 WHERE k.collection_id=f.collection_id),0)<>(SELECT COUNT(*) FROM catalog_titles t
			 WHERE t.collection_id=f.collection_id AND t.type='movie' AND t.browsable=1 AND t.adult=0 AND t.release_known=1
			 AND NOT EXISTS (SELECT 1 FROM catalog_tally_pending p WHERE p.key=t.key))),
			(SELECT COUNT(*) FROM catalog_franchises WHERE member_count<=0)`).Scan(&stale, &orphans); err != nil || stale != 0 || orphans != 0 {
			t.Fatalf("%s: %d franchises hold a stale known count, %d hold no member (err %v)", step, stale, orphans, err)
		}
		if folded {
			if _, err := c.foldLibraryTallies(ctx); err != nil {
				t.Fatal(err)
			}
			var left int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_franchise_known_delta`).Scan(&left); err != nil || left != 0 {
				t.Fatalf("%s: %d delta rows left after the fold (%v)", step, left, err)
			}
		}
		folded = !folded
	}
	movie(1, 10, released)
	movie(2, 10, released)
	movie(3, 20, upcoming)
	movie(4, 20, upcoming)
	movie(5, 30, 0)
	movie(6, 30, 0)
	movie(7, 40, released)
	movie(8, 40, upcoming)
	check("seeded") // 10 and 40
	exec(`UPDATE catalog_titles SET released_ts=? WHERE key=?`, released, int64(core.MovieKey(5)))
	check("an undated movie gained a date")
	exec(`UPDATE catalog_titles SET released_ts=? WHERE key=?`, now.Add(-10*time.Minute).Unix(), int64(core.MovieKey(3)))
	check("a movie released within the hour")
	exec(`UPDATE catalog_titles SET browsable=0 WHERE key=?`, int64(core.MovieKey(7)))
	check("a franchise lost its released movie")
	exec(`UPDATE catalog_titles SET collection_id=10 WHERE key=?`, int64(core.MovieKey(6)))
	check("a movie moved franchise")
	exec(`DELETE FROM catalog_titles WHERE key=?`, int64(core.MovieKey(1)))
	check("a movie was deleted")
	exec(`UPDATE catalog_franchises SET known_count=known_count+1 WHERE collection_id=30`)
	exec(`UPDATE catalog_franchises SET known_count=known_count-1 WHERE collection_id=30`)
	// Pending members: one moves franchise, one is deleted, one gains a
	// past date, and the rest settle once the clock passes their release.
	movie(9, 50, upcoming)
	movie(10, 50, upcoming)
	movie(11, 60, upcoming)
	check("a franchise of upcoming movies")
	exec(`UPDATE catalog_titles SET collection_id=60 WHERE key=?`, int64(core.MovieKey(10)))
	check("an upcoming movie moved franchise")
	exec(`UPDATE catalog_titles SET collection_id=70 WHERE key=?`, int64(core.MovieKey(11)))
	check("a lone upcoming movie moved to a new franchise")
	exec(`DELETE FROM catalog_titles WHERE key=?`, int64(core.MovieKey(11)))
	check("an upcoming movie was deleted")
	exec(`UPDATE catalog_titles SET released_ts=? WHERE key=?`, released, int64(core.MovieKey(10)))
	check("an upcoming movie gained a past date")

	// Multiple delta events per franchise must still produce one
	// correction. Before settling, franchise 80 has due titles and delta
	// events, while franchise 90 is still represented only by its deltas.
	movie(12, 80, upcoming)
	movie(13, 80, upcoming)
	later := now.Add(96 * time.Hour).Unix()
	movie(14, 90, later)
	movie(15, 90, later)
	now = now.Add(72 * time.Hour)
	check("due titles overlap the unfolded delta collections")
	if _, _, err := c.settleTallyPending(ctx); err != nil {
		t.Fatal(err)
	}
	check("the upcoming movies settled")
}
