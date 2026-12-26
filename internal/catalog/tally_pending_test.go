package catalog

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// pendingTestTitles is a library with members released from 40 days ago to
// 40 days ahead of now, one release a day per type, with genres,
// countries, studios and years, and one series with episodes.
func pendingTestTitles(now time.Time) []core.Title {
	var titles []core.Title
	for i := range 80 {
		day := now.Add(time.Duration(i-40)*24*time.Hour + time.Hour)
		for j, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
			key := core.MovieKey(int64(7000 + 2*i + j))
			if typ == core.TypeShow {
				key = core.ShowKey(int64(7000 + 2*i + j))
			}
			titles = append(titles, core.Title{Key: key, Type: typ, Title: fmt.Sprintf("Pending %s %02d", typ, i), Released: day,
				Year: day.Year(), Genres: []string{"Drama", fmt.Sprintf("G%d", i%3)}, Countries: []string{fmt.Sprintf("C%d", i%2)},
				Studios: []string{fmt.Sprintf("S%d", i%4)}, ContentRating: "PG"})
		}
	}
	return titles
}

// tallyState is every tally row after a fold, the pending rows, and the
// episode total.
func tallyState(t *testing.T, c *Catalog) string {
	t.Helper()
	ctx := t.Context()
	if _, err := c.foldLibraryTallies(ctx); err != nil {
		t.Fatal(err)
	}
	var out string
	for _, q := range []string{
		`SELECT COALESCE(group_concat(type||'/'||genre||'/'||rating_rank||'='||n,' '),'') FROM (SELECT * FROM catalog_browse_tally WHERE n<>0 ORDER BY type,genre,rating_rank) s`,
		`SELECT COALESCE(group_concat(type||'/'||facet||'/'||value||'/'||rating_rank||'='||n,' '),'') FROM (SELECT * FROM catalog_facet_tally WHERE n<>0 ORDER BY type,facet,value,rating_rank) s`,
		`SELECT COALESCE(group_concat(key||'@'||due,' '),'') FROM (SELECT * FROM catalog_tally_pending ORDER BY key) s`,
		`SELECT CAST(known AS TEXT) FROM catalog_episode_library_total WHERE id=1`,
	} {
		if store.DialectOf(c.db) == store.Postgres {
			q = pgGroupConcat(q)
		}
		var part string
		if err := c.db.QueryRowContext(ctx, q).Scan(&part); err != nil {
			t.Fatalf("%v: %s", err, q)
		}
		out += part + "\n"
	}
	return out
}

func pgGroupConcat(q string) string {
	r := q
	for _, pair := range [][2]string{
		{`group_concat(type||'/'||genre||'/'||rating_rank||'='||n,' ')`, `string_agg(type||'/'||genre||'/'||rating_rank||'='||n,' ')`},
		{`group_concat(type||'/'||facet||'/'||value||'/'||rating_rank||'='||n,' ')`, `string_agg(type||'/'||facet||'/'||value||'/'||rating_rank||'='||n,' ')`},
		{`group_concat(key||'@'||due,' ')`, `string_agg(key||'@'||due,' ')`},
	} {
		if len(r) >= len(pair[0]) {
			r = replaceOnce(r, pair[0], pair[1])
		}
	}
	return r
}

func replaceOnce(s, old, new string) string {
	for i := 0; i+len(old) <= len(s); i++ {
		if s[i:i+len(old)] == old {
			return s[:i] + new + s[i+len(old):]
		}
	}
	return s
}

// offlineTallyState rebuilds every count from the titles, stages the
// members released after horizon in one pass, and returns the result.
func offlineTallyState(t *testing.T, c *Catalog, horizon int64) string {
	t.Helper()
	ctx := t.Context()
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := clearUnairedOffline(ctx, tx, store.DialectOf(c.db)); err != nil {
		t.Fatal(err)
	}
	if err := rebuildBrowseTally(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := rebuildFacetTally(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := stagePendingOffline(ctx, tx, store.DialectOf(c.db), horizon); err != nil {
		t.Fatal(err)
	}
	if err := rebuildEpisodeLibraryCount(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := stageUnairedOffline(ctx, tx, store.DialectOf(c.db)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return tallyState(t, c)
}

func horizonOf(t *testing.T, c *Catalog) int64 {
	t.Helper()
	var h int64
	if err := c.db.QueryRowContext(t.Context(), `SELECT ts FROM catalog_tally_horizon WHERE id=1`).Scan(&h); err != nil {
		t.Fatal(err)
	}
	return h
}

// checkTotals compares each listing's total from the tally with a direct
// count of its predicate.
func checkTotals(t *testing.T, c *Catalog, when string) {
	t.Helper()
	ctx := t.Context()
	for _, f := range []core.Filter{
		{Type: core.TypeMovie}, {Type: core.TypeShow}, {},
		{Type: core.TypeMovie, Genres: []string{"G1"}}, {Type: core.TypeShow, Genres: []string{"Drama"}},
		{Type: core.TypeMovie, Countries: []string{"C0"}}, {Type: core.TypeShow, YearFrom: 1, YearTo: 9999},
	} {
		where, args, err := c.browseWhere(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		got, ok, err := c.tallyTotal(ctx, f, where, args)
		if err != nil || !ok {
			t.Fatalf("%s: type %q genres %v: tally total %v %v", when, f.Type, f.Genres, ok, err)
		}
		var want int
		if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles t WHERE `+where, args...).Scan(&want); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s: type %q genres %v countries %v years %d-%d: tally total %d, listing %d", when, f.Type, f.Genres, f.Countries, f.YearFrom, f.YearTo, got, want)
		}
	}
}

func dueByNow(t *testing.T, c *Catalog) int {
	t.Helper()
	var n int
	if err := c.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM catalog_tally_pending WHERE due<=?`, c.now().Unix()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Restarting between releases must preserve the next wake without touching
// the horizon or trying to claim an empty PostgreSQL restage queue.
func TestTallyQuietRestartKeepsNextRelease(t *testing.T) {
	c := newChunkTestCatalog(t)
	horizon := horizonOf(t, c)
	now := time.Unix(horizon, 0).UTC().Add(time.Hour)
	c.SetNow(func() time.Time { return now })
	quiet := func(want int64) {
		t.Helper()
		ctx, stats := store.WithQueryStats(t.Context())
		n, next, err := c.settleTallyPending(ctx)
		if err != nil || n != 0 || next != want {
			t.Fatalf("settled %d, next %d, err %v, want idle until %d", n, next, err, want)
		}
		if stats.Writes() != 0 || stats.WriteTransactions() != 0 || horizonOf(t, c) != horizon {
			t.Fatalf("quiet pass moved the horizon or wrote to the database: %v", stats.Statements())
		}
	}
	quiet(0)
	release := now.Add(time.Hour)
	if err := c.upsertMany(t.Context(), []core.Title{{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Later", Released: release}},
		upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	quiet(release.Unix())
	now = release
	if n, next, err := c.settleTallyPending(t.Context()); err != nil || n != 1 || next != 0 {
		t.Fatalf("settled %d, next %d, err %v, want the one due title", n, next, err)
	}
	horizon = release.Unix()
	quiet(0)
}

// Members released after the horizon are pending and out of the tallies;
// writes that move a release across it, change a pending title's genres or
// delete it keep the tallies exact; the settle pass moves the horizon and
// leaves the tallies an offline rebuild at that horizon would; and every
// listing's total stays exact throughout.
func TestTallyPendingFollowsWritesAndSettles(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	now := time.Now().Truncate(time.Second)
	c.SetNow(func() time.Time { return now })
	if _, _, err := c.settleTallyPending(ctx); err != nil {
		t.Fatal(err)
	}
	titles := pendingTestTitles(now)
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	if !c.tallyPendingReady(ctx) {
		t.Fatal("a new database is not staged")
	}
	if got := dueByNow(t, c); got != 0 {
		t.Fatalf("%d pending rows due right after writing", got)
	}
	var pending int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_tally_pending`).Scan(&pending); err != nil || pending != 80 {
		t.Fatalf("%d pending titles (%v), want the 80 released after now", pending, err)
	}
	checkTotals(t, c, "written")
	if got, want := tallyState(t, c), offlineTallyState(t, c, horizonOf(t, c)); got != want {
		t.Fatalf("written: online\n%s\noffline\n%s", got, want)
	}

	// A future movie moves into the past, a past series into the future, a
	// pending title gains a genre, and another pending title goes.
	moved := titles[100] // movie, 10 days ahead
	moved.Released = now.Add(-5 * 24 * time.Hour)
	back := titles[11] // series, 35 days ago
	back.Released = now.Add(20 * 24 * time.Hour)
	regenred := titles[120]
	regenred.Genres = append(regenred.Genres, "Added")
	if err := c.upsertMany(ctx, []core.Title{moved, back, regenred}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `DELETE FROM catalog_titles WHERE key=?`, titles[130].Key); err != nil {
		t.Fatal(err)
	}
	checkTotals(t, c, "rewritten")

	// Twelve days pass with no settle: the releases between are due, and
	// the totals stay exact while they are.
	now = now.Add(12 * 24 * time.Hour)
	if got := dueByNow(t, c); got != 2*12-1 {
		t.Fatalf("%d pending rows due after 12 days, want the 23 released meanwhile", got)
	}
	checkTotals(t, c, "lagging")
	settled, next, err := c.settleTallyPending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if settled != 23 || dueByNow(t, c) != 0 || next <= now.Unix() {
		t.Fatalf("settled %d, %d still due, next %d (now %d)", settled, dueByNow(t, c), next, now.Unix())
	}
	if horizonOf(t, c) != now.Unix() {
		t.Fatal("the horizon did not move to now")
	}
	checkTotals(t, c, "settled")
	if got, want := tallyState(t, c), offlineTallyState(t, c, now.Unix()); got != want {
		t.Fatalf("settled: online\n%s\noffline\n%s", got, want)
	}
}

// A database whose tallies count every member marks the ones released
// after the horizon in bounded chunks after it listens, and ends with the
// tallies an offline staging at that horizon gives.
func TestTallyPendingBackfillMatchesOffline(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	now := time.Now().Truncate(time.Second)
	c.SetNow(func() time.Time { return now })
	if err := c.upsertMany(ctx, pendingTestTitles(now), upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	horizon := horizonOf(t, c)
	want := offlineTallyState(t, c, horizon)

	// The counts as the previous release kept them: every member, nothing
	// pending.
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DELETE FROM catalog_tally_pending`} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := clearUnairedOffline(ctx, tx, store.DialectOf(c.db)); err != nil {
		t.Fatal(err)
	}
	if err := rebuildBrowseTally(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := rebuildFacetTally(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := rebuildEpisodeLibraryCount(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	chunk := markPendingChunks(store.DialectOf(c.db))
	for cursor, chunks := "", 0; ; chunks++ {
		if chunks > 10 {
			t.Fatal("the backfill did not finish")
		}
		tx, err := c.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		next, done, err := chunk(ctx, tx, cursor)
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		cursor = next
	}
	tx, err = c.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := stageUnairedOffline(ctx, tx, store.DialectOf(c.db)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := tallyState(t, c); got != want {
		t.Fatalf("online\n%s\noffline\n%s", got, want)
	}
	checkTotals(t, c, "backfilled")
}

// A settle transaction moves at most tallyPendingBatch titles and reads no
// pending row due after now, and a writer that keeps writing the library,
// one title above all, never stops the pass: the horizon reaches now, the
// title written throughout is settled once its writer lets go, and the
// totals stay exact while it waits.
func TestTallyPendingSettlesUnderSteadyWriter(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	start := time.Now().Truncate(time.Second)
	var clock sync.Mutex
	now := start
	c.SetNow(func() time.Time { clock.Lock(); defer clock.Unlock(); return now })
	var titles []core.Title
	for i := range 2*tallyPendingBatch + 50 {
		titles = append(titles, core.Title{Key: core.MovieKey(int64(20000 + i)), Type: core.TypeMovie,
			Title: fmt.Sprintf("Steady %d", i), Released: start.Add(time.Duration(i+1) * time.Minute), Genres: []string{"Drama"}})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	// A further pending title, released well after the rest.
	late := core.Title{Key: core.MovieKey(29999), Type: core.TypeMovie, Title: "Steady Late", Released: start.Add(30 * 24 * time.Hour), Genres: []string{"Drama"}}
	if err := c.upsertMany(ctx, []core.Title{late}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	clock.Lock()
	now = start.Add(24 * time.Hour)
	clock.Unlock()

	// One chunk reads only rows due by now, at most a batch of them.
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT COUNT(*) FROM (SELECT key FROM catalog_tally_pending WHERE due<=? AND (due>? OR (due=? AND key>?)) ORDER BY due,key LIMIT ?) s`,
		c.now().Unix(), int64(math.MinInt64), int64(math.MinInt64), int64(math.MinInt64), tallyPendingBatch)
	if err != nil {
		t.Fatal(err)
	}
	rows.Next()
	var first int
	rows.Scan(&first)
	rows.Close()
	tx.Rollback()
	if first != tallyPendingBatch {
		t.Fatalf("the first chunk reads %d rows, want %d", first, tallyPendingBatch)
	}

	// The writer rewrites the first title continuously and the others in
	// turn until told to stop.
	stop := make(chan struct{})
	var wrote sync.WaitGroup
	wrote.Add(1)
	writes := 0
	go func() {
		defer wrote.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			hot := titles[0]
			hot.Title = fmt.Sprintf("Steady Hot %d", i)
			other := titles[1+i%(len(titles)-1)]
			other.Popularity = float64(i)
			if err := c.upsertMany(ctx, []core.Title{hot, other}, upsertOpts{detail: true, browsable: true}); err != nil && ctx.Err() == nil {
				t.Error(err)
				return
			}
			writes++
		}
	}()
	passes := 0
	for {
		passes++
		if _, _, err := c.settleTallyPending(ctx); err != nil {
			t.Fatal(err)
		}
		// Only titles a writer held at that moment may still be due.
		if due := dueByNow(t, c); due <= 2 {
			break
		}
		if passes > 50 {
			t.Fatalf("%d titles still due after %d passes", dueByNow(t, c), passes)
		}
	}
	close(stop)
	wrote.Wait()
	if writes == 0 {
		t.Fatal("the writer never wrote")
	}
	checkTotals(t, c, "after the writer")
	if _, _, err := c.settleTallyPending(ctx); err != nil {
		t.Fatal(err)
	}
	if due := dueByNow(t, c); due != 0 || horizonOf(t, c) != c.now().Unix() {
		t.Fatalf("%d titles due and horizon %d after the writer let go (now %d)", due, horizonOf(t, c), c.now().Unix())
	}
	if got, want := tallyState(t, c), offlineTallyState(t, c, c.now().Unix()); got != want {
		t.Fatalf("online\n%s\noffline\n%s", got, want)
	}
}

// On PostgreSQL a title a writer holds is skipped, not waited for: it stays
// pending and due, in the read's correction, so every total stays exact,
// and the next pass after the writer commits settles it.
func TestTallyPendingSkipsAHeldTitle(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("row locks: PostgreSQL")
	}
	ctx := t.Context()
	start := time.Now().Truncate(time.Second)
	now := start
	c.SetNow(func() time.Time { return now })
	titles := pendingTestTitles(start)
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	now = start.Add(3 * 24 * time.Hour)
	hot := titles[82] // movie, released a day after start: due
	// The store problem: raised while a row has been due for longer than
	// tallyPendingStall, cleared once it settles.
	var problems []string
	c.SetTallyPendingHealth(func(problem string) { problems = append(problems, problem) })
	writer, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `UPDATE catalog_titles SET popularity=popularity+1 WHERE key=?`, hot.Key); err != nil {
		t.Fatal(err)
	}
	settled, _, err := c.settleTallyPending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var held int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_tally_pending WHERE key=? AND due<=?`, hot.Key, now.Unix()).Scan(&held); err != nil || held != 1 {
		t.Fatalf("the held title is not still due (%d, %v)", held, err)
	}
	if settled != 5 || dueByNow(t, c) != 1 {
		t.Fatalf("settled %d with %d still due, want the 5 others settled and the held one due", settled, dueByNow(t, c))
	}
	checkTotals(t, c, "held")
	if len(problems) != 1 || !strings.Contains(problems[0], hot.Released.UTC().Format(time.RFC3339)) {
		t.Fatalf("a title due for two days raised %q, want one problem naming its release", problems)
	}
	if _, _, err := c.settleTallyPending(ctx); err != nil {
		t.Fatal(err)
	}
	if len(problems) != 1 {
		t.Fatalf("an unchanged problem was reported again: %q", problems)
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.settleTallyPending(ctx); err != nil {
		t.Fatal(err)
	}
	if dueByNow(t, c) != 0 {
		t.Fatal("the title was not settled after its writer committed")
	}
	if len(problems) != 2 || problems[1] != "" {
		t.Fatalf("settling the title did not clear the problem: %q", problems)
	}
	if got, want := tallyState(t, c), offlineTallyState(t, c, now.Unix()); got != want {
		t.Fatalf("online\n%s\noffline\n%s", got, want)
	}
}

var _ = context.Background

// The pending set's franchise deltas sum, per franchise, to minus its
// pending known members, through every write and the settle, whatever
// order the franchise triggers run in.
func TestTallyPendingKeepsFranchiseKnownDeltas(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	now := time.Now().Truncate(time.Second)
	c.SetNow(func() time.Time { return now })
	if _, _, err := c.settleTallyPending(ctx); err != nil {
		t.Fatal(err)
	}
	released, upcoming := now.Add(-48*time.Hour).Unix(), now.Add(48*time.Hour).Unix()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	movie := func(tmdbID, colID, at int64) {
		exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,released_ts,browsable,adult,collection_id,collection_name)
			VALUES(?,'movie',?,'Movie','movie',?,1,0,?,'Saga')`, int64(core.MovieKey(tmdbID)), tmdbID, at, colID)
	}
	check := func(step string) {
		t.Helper()
		var wrong int
		if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
			SELECT collection_id, SUM(d) AS d FROM (
			 SELECT collection_id, d FROM catalog_franchise_known_delta
			 UNION ALL SELECT t.collection_id, 1 FROM catalog_titles t JOIN catalog_tally_pending p ON p.key=t.key
			 WHERE t.type='movie' AND t.browsable=1 AND t.adult=0 AND t.collection_id>0 AND t.release_known=1) x
			GROUP BY collection_id) s WHERE d<>0`).Scan(&wrong); err != nil || wrong != 0 {
			t.Fatalf("%s: %d franchises whose deltas are not minus their pending known members (%v)", step, wrong, err)
		}
	}
	movie(1, 10, released)
	movie(2, 10, upcoming)
	movie(3, 20, upcoming)
	movie(4, 20, upcoming)
	movie(5, 30, 0)
	check("seeded")
	exec(`UPDATE catalog_titles SET collection_id=30 WHERE key=?`, int64(core.MovieKey(3)))
	check("an upcoming movie moved franchise")
	exec(`UPDATE catalog_titles SET released_ts=? WHERE key=?`, upcoming, int64(core.MovieKey(5)))
	check("an undated movie gained a future date")
	exec(`UPDATE catalog_titles SET released_ts=? WHERE key=?`, released, int64(core.MovieKey(4)))
	check("an upcoming movie gained a past date")
	exec(`UPDATE catalog_titles SET browsable=0 WHERE key=?`, int64(core.MovieKey(2)))
	check("an upcoming movie left the library")
	exec(`DELETE FROM catalog_titles WHERE key=?`, int64(core.MovieKey(3)))
	check("an upcoming movie was deleted")
	movie(6, 40, upcoming)
	now = now.Add(72 * time.Hour)
	if _, _, err := c.settleTallyPending(ctx); err != nil {
		t.Fatal(err)
	}
	check("settled")
	var pending int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_tally_pending`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("%d titles still pending (%v)", pending, err)
	}
}
