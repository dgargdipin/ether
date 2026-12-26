package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/jackc/pgx/v5/pgconn"
)

// abortLog keeps every write PostgreSQL aborted, with the statement context
// that names the trigger and the row it waited on.
type abortLog struct {
	mu     sync.Mutex
	aborts []string
}

func (l *abortLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *abortLog) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *abortLog) WithGroup(string) slog.Handler            { return l }
func (l *abortLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "catalog: write aborted, retrying" {
		return nil
	}
	r.Attrs(func(a slog.Attr) bool {
		if err, ok := a.Value.Any().(error); ok {
			text := err.Error()
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) {
				text = pgErr.Code + " " + strings.Join(strings.Fields(pgErr.Where), " ")
			}
			l.mu.Lock()
			l.aborts = append(l.aborts, text)
			l.mu.Unlock()
		}
		return true
	})
	return nil
}

// #1729 (second report): a full catalogue re-sync while the episode
// backfill wrote catalog_titles deadlocked on catalog_episode_library_total
// (id=1) and other counters every catalogue writer shared. A sync writer
// stores shows and movies that share studios, genres, keywords and people
// while a backfill writer stores whole seasons of the same shows. Neither
// is ever aborted, and the episode total readers see stays exact.
func TestCatalogueSyncAndEpisodeBackfillDoNotDeadlock(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("SQLite admits one writer at a time")
	}
	aborts := &abortLog{}
	c, err := New(db, nil, config.Catalog{}, slog.New(aborts))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	stop := c.FollowCatalogueChanges(nil, nil)
	defer stop()

	const shows = 12
	people := func(seed int64) []core.Person {
		var cast []core.Person
		for i := range int64(6) {
			id := 1 + (seed*7+i*3)%40
			cast = append(cast, core.Person{TMDB: id, Name: fmt.Sprintf("Actor %d", id)})
		}
		return cast
	}
	facets := func(t *core.Title, seed int64) {
		t.Genres = []string{"Drama", []string{"Comedy", "Crime", "Mystery"}[seed%3]}
		t.Studios = []string{fmt.Sprintf("Studio %d", seed%4), "Network One"}
		t.Keywords = []string{"family", fmt.Sprintf("theme %d", seed%5)}
		t.Cast = people(seed)
	}
	show := func(id int64, round int) core.Title {
		t := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, IDs: core.IDs{TMDB: id},
			Title: fmt.Sprintf("Series %d take %d", id, round), Released: time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)}
		facets(&t, id+int64(round))
		return t
	}
	// The shows exist before the backfill starts, as after a first sync.
	var seed []core.Title
	for id := range int64(shows) {
		seed = append(seed, show(id+1, 0))
	}
	if err := c.upsertMany(ctx, seed, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}

	episode := func(show core.Title, season, ep int, cast []core.Person) core.Title {
		id := show.IDs.TMDB
		return core.Title{Key: core.EpisodeKey(id, season, ep), Type: core.TypeEpisode, ShowKey: show.Key, ShowIDs: show.IDs,
			ShowTitle: show.Title, Season: season, Episode: ep, Title: fmt.Sprintf("Chapter %d", ep),
			Released: time.Date(2000+season, 1, ep, 0, 0, 0, 0, time.UTC), Genres: show.Genres, Cast: cast}
	}
	reversed := func(cast []core.Person) []core.Person {
		out := slices.Clone(cast)
		slices.Reverse(out)
		return out
	}

	// The re-sync stores movies and episode summaries of the first half of
	// the series; the backfill stores whole seasons of the other half, so
	// the series locks never order the two. Both meet on the episode total
	// and on the people they share, which each takes in its own order.
	const rounds = 4
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Go(func() {
		for round := range rounds {
			var items []upsertItem
			committed := func(core.Title, refreshOutcome, bool) {}
			for i := range int64(40) {
				m := core.Title{Key: core.MovieKey(9000 + int64(round)*40 + i), Type: core.TypeMovie, IDs: core.IDs{TMDB: 9000 + int64(round)*40 + i},
					Title: fmt.Sprintf("Feature %d", i), Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}
				facets(&m, i)
				items = append(items, upsertItem{t: m, o: upsertOpts{browsable: true}, committed: committed})
			}
			for id := range int64(shows / 2) {
				parent := show(id+1, round+1)
				items = append(items, upsertItem{t: parent, o: upsertOpts{browsable: true}, committed: committed})
				for ep := range 4 {
					items = append(items, upsertItem{t: episode(parent, 20+round, ep+1, reversed(people(id+int64(ep)))), committed: committed})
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
			for id := int64(shows / 2); id < shows; id++ {
				parent := show(id+1, 0)
				season := core.Title{Key: core.SeasonKey(id+1, round+1), Type: core.TypeSeason, ShowKey: parent.Key, ShowIDs: parent.IDs,
					ShowTitle: parent.Title, Season: round + 1, Title: fmt.Sprintf("Season %d", round+1), Genres: parent.Genres,
					Released: time.Date(2000+round+1, 1, 1, 0, 0, 0, 0, time.UTC), ChildCount: 10}
				items := []upsertItem{{t: season, o: upsertOpts{detail: true, airDates: true}}}
				for ep := range 10 {
					items = append(items, upsertItem{t: episode(parent, round+1, ep+1, people(id+int64(ep))), o: upsertOpts{airDates: true}})
				}
				if err := c.writeLocalPage(ctx, items, false); err != nil {
					errs <- fmt.Errorf("backfill show %d season %d: %w", id+1, round+1, err)
					return
				}
			}
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if len(aborts.aborts) > 0 {
		counts := map[string]int{}
		for _, a := range aborts.aborts {
			counts[a]++
		}
		var lines []string
		for a, n := range counts {
			lines = append(lines, fmt.Sprintf("%3d× %s", n, a))
		}
		sort.Strings(lines)
		t.Fatalf("%d catalogue writes were aborted:\n%s", len(aborts.aborts), strings.Join(lines, "\n"))
	}

	// What readers see equals the parents the total summarises, before and
	// after the folds.
	exact := func(stage string) {
		t.Helper()
		var read, want int64
		if err := db.QueryRowContext(ctx, `SELECT `+episodeLibraryTotalSQL(store.Postgres)+`,
			(SELECT COALESCE(SUM(known*included),0) FROM catalog_episode_library_parent)`).Scan(&read, &want); err != nil {
			t.Fatal(err)
		}
		if read != want || want != shows/2*rounds*(10+4) {
			t.Fatalf("%s: episode total reads %d, parents hold %d, want %d", stage, read, want, shows/2*rounds*(10+4))
		}
		// The counts readers see equal a recount of what they count.
		for _, check := range []struct{ name, read, want string }{
			{"network buckets", "SELECT scope,studio,eligible,rating_rank,titles FROM network_index_count_totals",
				"SELECT scope,studio,eligible,rating_rank,COUNT(*) FROM network_index_members GROUP BY scope,studio,eligible,rating_rank"},
			{"keyword genres", "SELECT keyword,scope,studio,eligible,rating_rank,genre,titles FROM network_index_keyword_genre_totals",
				"SELECT keyword,scope,studio,eligible,rating_rank,genre,COUNT(*) FROM (SELECT DISTINCT m.keyword,m.scope,m.studio,m.eligible,m.rating_rank,LOWER(g.genre) AS genre,m.key" +
					" FROM network_index_keyword_members m JOIN catalog_genres g ON g.key=m.key WHERE g.genre<>'') x GROUP BY keyword,scope,studio,eligible,rating_rank,genre"},
			{"person credits", "SELECT person_tmdb,credits FROM catalog_person_names",
				"SELECT person_tmdb,COUNT(*) FROM catalog_credits WHERE person_tmdb>0 GROUP BY person_tmdb"},
			{"studio titles", "SELECT studio,titles FROM catalog_studio_names", "SELECT studio,COUNT(*) FROM catalog_studios GROUP BY studio"},
		} {
			var differ, rows int64
			if err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM ((`+check.read+` EXCEPT `+check.want+`) UNION ALL (`+
				check.want+` EXCEPT `+check.read+`)) d), (SELECT COUNT(*) FROM (`+check.want+`) w)`).Scan(&differ, &rows); err != nil {
				t.Fatal(err)
			}
			// No keyword is watched here, so it has no genre counts.
			if differ != 0 || (rows == 0) != (check.name == "keyword genres") {
				t.Fatalf("%s: %s differ from a recount in %d of %d rows", stage, check.name, differ, rows)
			}
		}
	}
	presence := func() (generation int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT generation FROM network_index_presence_generation WHERE id=1`).Scan(&generation); err != nil {
			t.Fatal(err)
		}
		return generation
	}
	exact("before the folds")
	generation := presence()
	if err := c.FoldCommittedCounters(ctx); err != nil {
		t.Fatal(err)
	}
	exact("after the folds")
	if after := presence(); after != generation {
		t.Fatalf("the network presence generation read %d before the fold and %d after", generation, after)
	}
	// Every stored genre, studio and keyword has its Emby number, and no
	// queue holds anything once folded.
	var unnumbered, queued int64
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM (SELECT 'genre:'||genre AS ref FROM catalog_genres UNION SELECT 'studio:'||studio FROM catalog_studios
		 UNION SELECT 'tag:'||keyword FROM catalog_keywords) r
		 WHERE NOT EXISTS (SELECT 1 FROM frontend_compact_ids i WHERE i.surface='emby' AND i.kind='facet-named' AND i.ref=r.ref)),
		(SELECT COUNT(*) FROM catalog_episode_library_pending)+(SELECT COUNT(*) FROM network_index_presence_pending)
		 +(SELECT COUNT(*) FROM emby_facet_pending)+(SELECT COUNT(*) FROM network_index_counts_pending)
		 +(SELECT COUNT(*) FROM network_index_keyword_genre_pending)+(SELECT COUNT(*) FROM catalog_title_counter_changes)`).Scan(&unnumbered, &queued); err != nil {
		t.Fatal(err)
	}
	if unnumbered != 0 || queued != 0 {
		t.Fatalf("after the folds: %d facet names without an Emby number, %d changes still queued", unnumbered, queued)
	}
}

// The cycle of the #1729 report, step by step: a backfill stores an
// episode (the episode total changes) and then a guest star's credit; a
// sync has just stored a credit for the same person and then stores an
// episode of another series. With the total updated in place, each waits
// on the row the other holds and PostgreSQL aborts one of them (40P01).
// The writers now only queue the total's change, so the sync commits and
// the backfill takes the person after it.
func TestEpisodeTotalTakesNoLockWritersWaitOn(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("SQLite admits one writer at a time")
	}
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	first, second := core.ShowKey(1), core.ShowKey(2)
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,released_ts,browsable) VALUES(?,'show','One',100,1),(?,'show','Two',100,1)`,
		int64(first), int64(second)); err != nil {
		t.Fatal(err)
	}
	begin := func() *sql.Tx {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { tx.Rollback() })
		return tx
	}
	episode := func(tx *sql.Tx, show core.RatingKey, tmdb int64) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,released_ts,show_key,season,episode) VALUES(?,'episode','Pilot',200,?,1,1)`,
			int64(core.EpisodeKey(tmdb, 1, 1)), int64(show))
		return err
	}
	const credit = `INSERT INTO catalog_credits(key,person_tmdb,name) VALUES(?,77,'Guest Star')`
	backfill, sync := begin(), begin()
	var backfillPID int
	if err := backfill.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&backfillPID); err != nil {
		t.Fatal(err)
	}
	if err := episode(backfill, first, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := sync.ExecContext(ctx, credit, int64(core.MovieKey(5))); err != nil {
		t.Fatal(err)
	}
	backfillDone := make(chan error, 1)
	go func() {
		_, err := backfill.ExecContext(ctx, credit, int64(core.EpisodeKey(1, 1, 1)))
		if err == nil {
			err = backfill.Commit()
		}
		backfillDone <- err
	}()
	for {
		var waiting bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE pid=? AND NOT granted)`, backfillPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-backfillDone:
			t.Fatalf("the backfill took the person while the sync held it: %v", err)
		default:
		}
	}
	syncErr := episode(sync, second, 2)
	if syncErr == nil {
		syncErr = sync.Commit()
	}
	if err := <-backfillDone; err != nil || syncErr != nil {
		t.Fatalf("backfill: %v; sync: %v", err, syncErr)
	}
	for _, stage := range []string{"before the fold", "after the fold"} {
		var total int64
		if err := db.QueryRowContext(ctx, `SELECT `+episodeLibraryTotalSQL(store.Postgres)).Scan(&total); err != nil {
			t.Fatal(err)
		}
		if total != 2 {
			t.Fatalf("%s: the episode total reads %d, want 2", stage, total)
		}
		if err := c.FoldCommittedCounters(ctx); err != nil {
			t.Fatal(err)
		}
	}
}
