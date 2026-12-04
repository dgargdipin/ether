package catalog

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// changesRecorder serves an empty /changes feed and remembers each window's
// start, per type.
type changesRecorder struct {
	TMDB
	starts map[bool][]time.Time
}

func (r *changesRecorder) Changes(_ context.Context, tv bool, start, _ time.Time, _ int) (*tmdb.Paged[tmdb.ChangedID], error) {
	if r.starts == nil {
		r.starts = map[bool][]time.Time{}
	}
	r.starts[tv] = append(r.starts[tv], start)
	return &tmdb.Paged[tmdb.ChangedID]{TotalPages: 1}, nil
}

// The change feed keeps its day per type: a type with no library stops
// advancing, so a library added back later reads the edits made meanwhile.
func TestChangeFeedProgressIsPerType(t *testing.T) {
	ctx := context.Background()
	c := universeCatalog(t, newUniverse(), config.Catalog{}, false)
	rec := &changesRecorder{TMDB: c.tmdb()}
	c.SetTMDB(rec)
	today := c.now().UTC().Truncate(24 * time.Hour)
	stale := today.AddDate(0, 0, -9)
	for _, tv := range []bool{false, true} {
		if err := c.setMeta(ctx, changesKey(tv), stale.Format("2006-01-02")); err != nil {
			t.Fatal(err)
		}
	}

	c.SetTMDBDemand(func() TMDBDemand { return TMDBDemand{Shows: true} })
	if err := c.syncChanges(ctx); err != nil {
		t.Fatal(err)
	}
	if got := c.getMeta(ctx, changesKey(true)); got != today.Format("2006-01-02") {
		t.Fatalf("shows did not advance: %q", got)
	}
	if got := c.getMeta(ctx, changesKey(false)); got != stale.Format("2006-01-02") {
		t.Fatalf("movies advanced with no Movies library: %q", got)
	}
	if len(rec.starts[false]) != 0 {
		t.Fatalf("movie changes read with no Movies library: %v", rec.starts[false])
	}

	// A Movies library comes back: its feed resumes where it stopped.
	c.SetTMDBDemand(func() TMDBDemand { return TMDBDemand{Movies: true, Shows: true} })
	if err := c.syncChanges(ctx); err != nil {
		t.Fatal(err)
	}
	if len(rec.starts[false]) == 0 || !rec.starts[false][0].Equal(stale) {
		t.Fatalf("movie feed did not catch up from %v: %v", stale, rec.starts[false])
	}
}

// A type with no feed day of its own resumes from the shared day older
// versions kept, and a first pass records today for that type alone.
func TestChangeFeedInheritsTheSharedDay(t *testing.T) {
	ctx := context.Background()
	c := universeCatalog(t, newUniverse(), config.Catalog{}, false)
	rec := &changesRecorder{TMDB: c.tmdb()}
	c.SetTMDB(rec)
	today := c.now().UTC().Truncate(24 * time.Hour)
	old := today.AddDate(0, 0, -3)
	if err := c.setMeta(ctx, "changes_since", old.Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	if err := c.syncChanges(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tv := range []bool{false, true} {
		if len(rec.starts[tv]) == 0 || !rec.starts[tv][0].Equal(old) {
			t.Fatalf("tv=%t did not resume from the shared day: %v", tv, rec.starts[tv])
		}
	}

	c2 := universeCatalog(t, newUniverse(), config.Catalog{}, false)
	c2.SetTMDBDemand(func() TMDBDemand { return TMDBDemand{Movies: true} })
	c2.SetTMDB(&changesRecorder{TMDB: c2.tmdb()})
	if err := c2.syncChanges(ctx); err != nil {
		t.Fatal(err)
	}
	if c2.getMeta(ctx, changesKey(false)) == "" || c2.getMeta(ctx, changesKey(true)) != "" {
		t.Fatalf("first pass recorded movies=%q shows=%q", c2.getMeta(ctx, changesKey(false)), c2.getMeta(ctx, changesKey(true)))
	}
}

// With one type wanted, the undetailed-by-popularity read must seek that
// type's own queue: the shared queue cannot seek by type and is walked past
// every undetailed title of the other one (533 -> 40,121 SQLite steps as the
// unwanted type grew from 100 to 10,000 rows).
func TestWarmQueueSeeksByType(t *testing.T) {
	ctx := context.Background()
	c := universeCatalog(t, newUniverse(), config.Catalog{}, false)
	for _, tc := range []struct {
		demand TMDBDemand
		index  string
	}{
		{TMDBDemand{Movies: true}, "catalog_titles_warm_queue_movie"},
		{TMDBDemand{Shows: true}, "catalog_titles_warm_queue_show"},
	} {
		eligible := ` browsable=1 AND adult=0 AND type='` + demandMediaType(tc.demand.Shows) + `' AND release_known=1 AND released_ts<=?`
		rows, err := c.db.QueryContext(ctx, `EXPLAIN QUERY PLAN `+c.warmQueueSQL(tc.demand, eligible), time.Now().Unix(), 10)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		if !strings.Contains(strings.Join(plan, "\n"), tc.index) {
			t.Fatalf("demand %+v does not seek %s: %v", tc.demand, tc.index, plan)
		}
	}
}

// WarmDetails reads only the types that have a library.
func TestWarmDetailsReadsOnlyDemandedTypes(t *testing.T) {
	ctx := context.Background()
	c := universeCatalog(t, newUniverse(), config.Catalog{}, false)
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, ti := range []core.Title{
		{Key: core.MovieKey(900001), IDs: core.IDs{TMDB: 900001}, Type: core.TypeMovie, Title: "M", Year: 2020, Released: released, Popularity: 50, VoteCount: 200},
		{Key: core.ShowKey(900002), IDs: core.IDs{TMDB: 900002}, Type: core.TypeShow, Title: "S", Year: 2020, Released: released, Popularity: 50, VoteCount: 200},
	} {
		if err := c.UpsertTitle(ctx, ti, true); err != nil {
			t.Fatal(err)
		}
	}
	queue := func(demand TMDBDemand) []core.RatingKey {
		var keys []core.RatingKey
		eligible := ` browsable=1 AND adult=0 AND type='` + demandMediaType(demand.Shows) + `' AND release_known=1 AND released_ts<=?`
		rows, err := c.db.QueryContext(ctx, c.warmQueueSQL(demand, eligible), time.Now().Unix(), 10)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var k int64
			if err := rows.Scan(&k); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, core.RatingKey(k))
		}
		return keys
	}
	if got := queue(TMDBDemand{Movies: true}); len(got) != 1 || got[0] != core.MovieKey(900001) {
		t.Fatalf("movies-only queue = %v", got)
	}
	if got := queue(TMDBDemand{Shows: true}); len(got) != 1 || got[0] != core.ShowKey(900002) {
		t.Fatalf("shows-only queue = %v", got)
	}
	c.SetTMDBDemand(func() TMDBDemand { return TMDBDemand{} })
	if n, err := c.WarmDetails(ctx, 10); err != nil || n != 0 {
		t.Fatalf("WarmDetails with no library = %d, %v", n, err)
	}
}

// Ratings sweep per type: a type with no library is left alone, keeps its
// own cursor, and finishes when it comes back.
func TestRatingSweepIsPerType(t *testing.T) {
	ctx := context.Background()
	c := universeCatalog(t, newUniverse(), config.Catalog{}, false)
	if !c.ratingsPending(ctx) || c.ratingsDone(ctx, false) || c.ratingsDone(ctx, true) {
		t.Fatal("a fresh catalogue has no rating sweep done")
	}
	if err := c.setMeta(ctx, ratingModelTypeKey(false), ratingModel); err != nil {
		t.Fatal(err)
	}
	if !c.ratingsDone(ctx, false) || c.ratingsDone(ctx, true) || !c.ratingsPending(ctx) {
		t.Fatal("finishing movies finished shows")
	}
	if err := c.setMeta(ctx, ratingModelKey, ratingModel); err != nil {
		t.Fatal(err)
	}
	if !c.ratingsDone(ctx, true) || c.ratingsPending(ctx) {
		t.Fatal("the shared flag older versions set covers both types")
	}
}

// The tail index records the types it was built from, so a same-day change
// in which types have a library rebuilds it (the export day is unchanged),
// and a type with no library is left out of it.
func TestTailRebuildsWhenTypesChangeOnTheSameDay(t *testing.T) {
	ctx := context.Background()
	u := newUniverse()
	c := universeCatalog(t, u, config.Catalog{}, true)
	c.tail.dir = t.TempDir()
	c.SetTMDB(u)
	c.exports = u
	t.Cleanup(func() { c.installTail(nil) })
	key := core.MovieKey(u.movies[0].id)

	if err := c.refreshTail(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.tailEntry(key); !ok {
		t.Fatal("movies missing from the first build")
	}
	if got, _, _ := strings.Cut(c.getMeta(ctx, tailTypesKey), "@"); got != "movie,show" {
		t.Fatalf("recorded types = %q", got)
	}

	// The last Movies library is deleted: the same-day export is the same
	// age, but the index no longer carries movies.
	c.SetTMDBDemand(func() TMDBDemand { return TMDBDemand{Shows: true} })
	if err := c.refreshTail(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.tailEntry(key); ok {
		t.Fatal("a type with no library is still in the index")
	}
	if got, _, _ := strings.Cut(c.getMeta(ctx, tailTypesKey), "@"); got != "show" {
		t.Fatalf("recorded types = %q", got)
	}

	// And one is added back the same day: movies return.
	c.SetTMDBDemand(func() TMDBDemand { return TMDBDemand{Movies: true, Shows: true} })
	if err := c.refreshTail(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.tailEntry(key); !ok {
		t.Fatal("same-day re-add left a stale index without movies")
	}
	if c.getMeta(ctx, namesWalkedKey(false)) == "" {
		t.Fatal("the movie names were not walked after the type came back")
	}
}

// With no library at all nothing is built or walked.
func TestTailStaysIdleWithoutLibraries(t *testing.T) {
	ctx := context.Background()
	u := newUniverse()
	c := universeCatalog(t, u, config.Catalog{}, true)
	c.tail.dir = t.TempDir()
	c.SetTMDB(u)
	c.exports = u
	c.SetTMDBDemand(func() TMDBDemand { return TMDBDemand{} })
	if err := c.refreshTail(ctx); err != nil {
		t.Fatal(err)
	}
	if c.TailStatus().Ready {
		t.Fatal("tail built with no library")
	}
}
