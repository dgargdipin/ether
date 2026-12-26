package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// #1729: a tracked sync chunk failed at COMMIT with 40001 whenever another
// writer committed while it was open, because both folded into the same
// section hub and search counter rows at commit. The other writer commits
// here from inside the chunk, on its own connection, before the chunk
// commits. The chunk must commit on its first attempt.
func TestSyncChunkCommitsPastAnotherWriter(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("SQLite admits one writer at a time")
	}
	ctx := t.Context()
	if err := c.upsertMany(ctx, counterMovies(1, 8, "Seed"), upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.FoldCommittedCounters(ctx); err != nil {
		t.Fatal(err)
	}
	before := readCounters(t, c)

	attempts := 0
	var outcomes []refreshOutcome
	committed := func(_ core.Title, outcome refreshOutcome, _ bool) { outcomes = append(outcomes, outcome) }
	var items []upsertItem
	for _, title := range append(counterMovies(1, 4, "Renamed"), counterMovies(100, 4, "Fresh")...) {
		items = append(items, upsertItem{t: title, o: upsertOpts{browsable: true}, committed: committed})
	}
	other := func(ctx context.Context, _ *sql.Tx) error {
		attempts++
		outcomes = outcomes[:0]
		// A local metadata write of other movies with the same genres and
		// words commits while the chunk is still open.
		var local []upsertItem
		for _, title := range append(counterMovies(5, 2, "Renamed"), counterMovies(200, 2, "Fresh")...) {
			local = append(local, upsertItem{t: title, o: upsertOpts{browsable: true, detail: true}})
		}
		return c.writeLocalPage(ctx, local, false)
	}
	if err := c.upsertSummaryChunks(ctx, items, other); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || c.abortedWrites.Load() != 0 {
		t.Fatalf("chunk ran %d times with %d aborted writes, want once with none", attempts, c.abortedWrites.Load())
	}
	want := map[refreshOutcome]int{refreshUpdated: 4, refreshInserted: 4}
	got := map[refreshOutcome]int{}
	for _, outcome := range outcomes {
		got[outcome]++
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("outcomes %v, want %v", got, want)
	}
	assertCountersExact(t, c, before, 6)
}

// Two writers, a catalogue sync and a local metadata scan, write titles
// that share genres, words and both section hub rows, while the folds run
// as their commits wake them. Both make progress, nothing is retried, and
// every reader-facing total is exact before and after the folds.
func TestConcurrentCatalogueWritersKeepCountersExact(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	postgres := store.DialectOf(c.db) == store.Postgres
	stop := c.FollowCatalogueChanges(nil, nil)
	defer stop()
	before := readCounters(t, c)

	const rounds = 6
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	var inserted int
	wg.Go(func() {
		for round := range rounds {
			var items []upsertItem
			committed := func(_ core.Title, outcome refreshOutcome, _ bool) {
				if outcome == refreshInserted {
					inserted++
				}
			}
			// New titles each round, and a rename of the previous round's.
			for _, title := range counterMovies(int64(1000+round*40), 40, fmt.Sprintf("Sync %d", round)) {
				items = append(items, upsertItem{t: title, o: upsertOpts{browsable: true}, committed: committed})
			}
			if round > 0 {
				for _, title := range counterMovies(int64(1000+(round-1)*40), 20, fmt.Sprintf("Sync again %d", round)) {
					items = append(items, upsertItem{t: title, o: upsertOpts{browsable: true}, committed: committed})
				}
			}
			if err := c.upsertSummaryChunks(ctx, items); err != nil {
				errs <- fmt.Errorf("sync round %d: %w", round, err)
				return
			}
		}
	})
	wg.Go(func() {
		for round := range rounds {
			var items []upsertItem
			for _, title := range counterMovies(5000, 30, fmt.Sprintf("Local %d", round)) {
				items = append(items, upsertItem{t: title, o: upsertOpts{browsable: true, detail: true}})
			}
			if err := c.writeLocalPage(ctx, items, false); err != nil {
				errs <- fmt.Errorf("local round %d: %w", round, err)
				return
			}
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if inserted != rounds*40 {
		t.Fatalf("sync classified %d inserts, want %d", inserted, rounds*40)
	}
	if postgres && c.abortedWrites.Load() != 0 {
		t.Fatalf("%d catalogue writes were aborted and retried, want none", c.abortedWrites.Load())
	}
	assertCountersExact(t, c, before, rounds*40+30)
}

// counterMovies are n released movies from key first. Their titles share
// words and their genres overlap, so every write meets the same counters.
func counterMovies(first int64, n int, prefix string) []core.Title {
	titles := make([]core.Title, 0, n)
	for i := range int64(n) {
		titles = append(titles, core.Title{
			Key:      core.MovieKey(first + i),
			Type:     core.TypeMovie,
			Title:    fmt.Sprintf("%s Starlight %d", prefix, first+i),
			Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC),
			Genres:   []string{"Drama", fmt.Sprintf("Genre %d", (first+i)%3)},
		})
	}
	return titles
}

type counterRead struct {
	movieGeneration int64
	movies          int
}

func readCounters(t *testing.T, c *Catalog) counterRead {
	t.Helper()
	var r counterRead
	d := store.DialectOf(c.db)
	if err := c.db.QueryRowContext(t.Context(), `SELECT `+SectionHubRevisionSQL(d, "movie", "generation")+`,
		(SELECT COUNT(*) FROM catalog_titles WHERE type='movie')`).Scan(&r.movieGeneration, &r.movies); err != nil {
		t.Fatal(err)
	}
	return r
}

// assertCountersExact compares what readers see with the rows the counters
// summarise, then folds and compares again: a fold never changes a read.
func assertCountersExact(t *testing.T, c *Catalog, before counterRead, movies int) {
	t.Helper()
	ctx := t.Context()
	check := func(stage string) counterRead {
		t.Helper()
		r := readCounters(t, c)
		if r.movies-before.movies != movies {
			t.Fatalf("%s: %d new movies, want %d", stage, r.movies-before.movies, movies)
		}
		if r.movieGeneration <= before.movieGeneration {
			t.Fatalf("%s: movie section revision %d did not move from %d", stage, r.movieGeneration, before.movieGeneration)
		}
		// Every gram's counted documents equal its postings.
		var wrong int
		var sample string
		err := c.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MIN(gram),'') FROM (
			SELECT COALESCE(p.gram,f.gram) AS gram FROM
			 (SELECT gram,COUNT(*) AS documents,SUM(CASE WHEN kind='movie' THEN 1 ELSE 0 END) AS movies FROM catalog_search_postings GROUP BY gram) p
			 FULL JOIN (SELECT gram,documents,movies FROM `+searchFrequencyFrom(store.DialectOf(c.db), "")+` WHERE documents<>0 OR movies<>0) f ON f.gram=p.gram
			WHERE p.gram IS NULL OR f.gram IS NULL OR p.documents<>f.documents OR p.movies<>f.movies) wrong`).Scan(&wrong, &sample)
		if err != nil {
			t.Fatal(err)
		}
		if wrong != 0 {
			t.Fatalf("%s: %d search term counts differ from their postings (first %q)", stage, wrong, sample)
		}
		frequencies, err := c.storedPostingFrequencies(ctx, []string{"v:starlight"})
		if err != nil {
			t.Fatal(err)
		}
		var postings int64
		if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_search_postings WHERE gram='v:starlight'`).Scan(&postings); err != nil {
			t.Fatal(err)
		}
		if postings == 0 || frequencies["v:starlight"] != postings {
			t.Fatalf("%s: search reads %d titles with the word, postings hold %d", stage, frequencies["v:starlight"], postings)
		}
		return r
	}
	read := check("before the folds")
	if err := c.FoldCommittedCounters(ctx); err != nil {
		t.Fatal(err)
	}
	folded := check("after the folds")
	if folded.movieGeneration != read.movieGeneration {
		t.Fatalf("folding moved the movie section revision from %d to %d", read.movieGeneration, folded.movieGeneration)
	}
	if store.DialectOf(c.db) != store.Postgres {
		return
	}
	for _, queue := range []string{"catalog_section_hub_pending", "catalog_search_frequency_delta"} {
		var left int
		if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+queue).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if left != 0 {
			t.Fatalf("%d committed rows left in %s after the folds", left, queue)
		}
	}
	// Spellings follow the folded counts exactly.
	var missing, stale int
	if err := c.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM catalog_search_frequency f WHERE f.documents>0 AND f.gram>='v:' AND f.gram<'v;'
		  AND length(f.gram) BETWEEN 5 AND 22 AND NOT EXISTS(SELECT 1 FROM catalog_search_spellings s WHERE s.word=substr(f.gram,3))),
		(SELECT COUNT(*) FROM catalog_search_spellings s WHERE NOT EXISTS(
		  SELECT 1 FROM catalog_search_frequency f WHERE f.gram='v:'||s.word AND f.documents>0))`).Scan(&missing, &stale); err != nil {
		t.Fatal(err)
	}
	if missing != 0 || stale != 0 {
		t.Fatalf("spellings: %d words missing, %d stale", missing, stale)
	}
}

// A writer that does not reserve title keys inserts a key the chunk read
// as new. The chunk's insert waits for that writer, finds the row, and is
// retried once from the committed row instead of counting an insert.
func TestSyncChunkRetriesAKeyAnotherWriterInserted(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("SQLite admits one writer at a time")
	}
	ctx := t.Context()
	key := core.MovieKey(7)
	other, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Rollback()
	if _, err := other.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,released_ts,browsable) VALUES(?,'movie','Other',978307200,1)`, int64(key)); err != nil {
		t.Fatal(err)
	}
	var otherPID int
	if err := other.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&otherPID); err != nil {
		t.Fatal(err)
	}
	var outcomes []refreshOutcome
	done := make(chan error, 1)
	go func() {
		items := []upsertItem{{t: counterMovies(7, 1, "Sync")[0], o: upsertOpts{browsable: true},
			committed: func(_ core.Title, outcome refreshOutcome, _ bool) { outcomes = append(outcomes, outcome) }}}
		done <- c.upsertSummaryChunks(ctx, items)
	}()
	// Commit the other insert once the chunk waits on it.
	for {
		var waiting bool
		if err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
			WHERE CAST(? AS INTEGER)=ANY(pg_blocking_pids(pid)))`, otherPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("the chunk finished before the other insert committed: %v", err)
		default:
		}
	}
	if err := other.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if c.abortedWrites.Load() != 1 || len(outcomes) != 1 || outcomes[0] == refreshInserted {
		t.Fatalf("aborted %d times with outcomes %v, want one retry that updates the row", c.abortedWrites.Load(), outcomes)
	}
	var title string
	if err := c.db.QueryRowContext(ctx, `SELECT title FROM catalog_titles WHERE key=?`, int64(key)).Scan(&title); err != nil || title != "Sync Starlight 7" {
		t.Fatalf("title %q, err %v", title, err)
	}
}
