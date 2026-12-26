package catalog

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestTallyUnairedBackfillAndClock(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	now := time.Unix(horizonOf(t, c), 0).UTC()
	c.SetNow(func() time.Time { return now })
	aired := core.ShowKey(1)
	waiting := core.ShowKey(2)
	never := core.ShowKey(3)
	due := now.Add(2 * time.Hour)
	release := now.Add(-72 * time.Hour)
	episode := core.EpisodeKey(2, 1, 1)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec("CREATE TABLE IF NOT EXISTS availability_releases(rating_key BIGINT NOT NULL, state TEXT NOT NULL)")
	for _, show := range []core.RatingKey{aired, waiting, never} {
		exec(`INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable) VALUES(?,'show','Series','Series',?,1)`, show, release.Unix())
	}
	exec(`UPDATE catalog_titles SET last_air_ts=? WHERE key=?`, release.Unix(), aired)
	exec(`INSERT INTO catalog_titles(key,type,title,sort_title,show_key,season,episode,released_ts,browsable)
 VALUES(?,'episode','Episode','Episode',?,1,1,?,1)`, episode, waiting, due.Unix())

	// Recreate the committed state after the writer migration, before the
	// backfill. The old rows already count the release stage.
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, q := range unairedKeyRows("SELECT key FROM catalog_tally_unaired", "-1") {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM catalog_tally_unaired"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM schema_migrations WHERE component=? AND version=?", tallyUnairedComponent, tallyUnairedBackfill); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	check := func(ready bool, wantShows, wantEpisodes int) {
		t.Helper()
		f := core.Filter{Type: core.TypeShow, GateShowAired: true, ShowGateCutoff: now.Add(-24 * time.Hour).Unix(), GateNow: now.Unix()}
		shape, ok := c.tallyShape(f)
		if !ok || shape.unaired != ready {
			t.Fatalf("tally shape active=%v, unaired=%v, want %v", ok, shape.unaired, ready)
		}
		arms, _ := c.airedArms(shape, f)
		if got := strings.Contains(strings.Join(arms, " "), "aired_at IS NULL"); got == ready {
			t.Fatalf("unexpected correction arms: %v", arms)
		}
		where, args, err := c.browseWhere(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		n, ok, err := c.tallyTotal(ctx, f, where, args)
		if err != nil || !ok || n != wantShows {
			t.Fatalf("gated shows=%d, used tally=%v, err=%v, want %d", n, ok, err, wantShows)
		}
		query, bind, ok := c.episodeLibraryKnown(ctx, f, where, args)
		if !ok {
			t.Fatal("gated episodes did not use the library tally")
		}
		if err := c.db.QueryRowContext(ctx, query, bind...).Scan(&n); err != nil || n != wantEpisodes {
			t.Fatalf("gated episode weight=%d, err=%v, want %d", n, err, wantEpisodes)
		}
	}
	check(false, 1, 0)
	if err := store.Migrate(ctx, c.db); err != nil {
		t.Fatal(err)
	}
	check(true, 1, 0)
	if err := RebuildLibraryCounts(ctx, c.db, now); err != nil {
		t.Fatal(err)
	}
	check(true, 1, 0)
	if n, next, err := c.settleTallyPending(ctx); err != nil || n != 0 || next != due.Unix() {
		t.Fatalf("settled %d, next %d, err %v, want next airing %d", n, next, err, due.Unix())
	}

	now = due.Add(2 * time.Hour)
	check(true, 2, 1)
	if settled, _, err := c.settleTallyPending(ctx); err != nil || settled != 1 {
		t.Fatalf("settled %d, err=%v, want 1", settled, err)
	}
	check(true, 2, 1)
	exec("DELETE FROM catalog_titles WHERE key=?", episode)
	check(true, 1, 0)
}

func TestTallyUnairedBrowseCorrections(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	pg := store.DialectOf(c.db) == store.Postgres
	now := time.Unix(horizonOf(t, c), 0).UTC()
	c.SetNow(func() time.Time { return now })
	airAt := now.Add(2 * time.Hour)
	release := now.Add(-72 * time.Hour).Unix()
	aired, due, never := core.ShowKey(1), core.ShowKey(2), core.ShowKey(3)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE IF NOT EXISTS availability_releases(rating_key BIGINT NOT NULL, state TEXT NOT NULL)`)
	for _, show := range []core.RatingKey{aired, due, never} {
		exec(`INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable) VALUES(?,'show','Series','Series',?,1)`, show, release)
		exec(`INSERT INTO catalog_genres(key,genre) VALUES(?,'Drama')`, show)
	}
	exec(`UPDATE catalog_titles SET last_air_ts=? WHERE key=?`, release, aired)
	exec(`INSERT INTO catalog_titles(key,type,title,sort_title,show_key,season,episode,released_ts,browsable)
 VALUES(?,'episode','Episode','Episode',?,1,1,?,1)`, core.EpisodeKey(2, 1, 1), due, airAt.Unix())
	exec(`INSERT INTO catalog_genres(key,genre) VALUES(?,'Comedy')`, due)
	if _, err := c.foldLibraryTallies(ctx); err != nil {
		t.Fatal(err)
	}

	// Leave both signs of the genre change in the live delta log.
	exec(`DELETE FROM catalog_genres WHERE key=? AND genre='Drama'`, aired)
	exec(`INSERT INTO catalog_genres(key,genre) VALUES(?,'Comedy')`, aired)
	if pg {
		// The due series can also appear in the restage queue, including
		// repeated entries for the same series. Apply its correction once.
		exec(`INSERT INTO catalog_tally_unaired_pending(key) VALUES(?),(?)`, due, due)
		store.CaptureStatementArgs(true)
		defer store.CaptureStatementArgs(false)
	}
	filter := core.Filter{Type: core.TypeShow, GateShowAired: true, ShowGateCutoff: now.Add(-24 * time.Hour).Unix()}
	shape, ok := c.tallyShape(filter)
	if !ok || !shape.unaired {
		t.Fatal("expected the ready unaired tally")
	}
	// PostgreSQL can fetch several genres for this title in one heap visit
	// using the primary-key bitmap. Require the same outer key in both
	// the heap recheck and its bitmap child.
	genreBitmap := regexp.MustCompile(`Bitmap Heap Scan on catalog_genres pair [^\n]+\n\s+Recheck Cond: \(key = title\.key\)\n(?:\s+Filter: [^\n]+\n)?\s+->\s+Bitmap Index Scan on catalog_genres_pkey [^\n]+\n\s+Index Cond: \(key = title\.key\)`)
	check := func(wantTotal, wantDrama int, checkPlan bool) {
		t.Helper()
		filter.GateNow = now.Unix()
		measured, stats := store.WithQueryStats(ctx)
		where, args, err := c.browseWhere(measured, filter)
		if err != nil {
			t.Fatal(err)
		}
		if total, ok, err := c.tallyTotal(measured, filter, where, args); err != nil || !ok || total != wantTotal {
			t.Fatalf("gated total=%d, used tally=%v, err=%v, want %d", total, ok, err, wantTotal)
		}
		genres, ok, err := c.facetFromTally(measured, filter, "genre", where, args)
		wantGenres := []core.FacetValue{{Key: "Comedy", Count: wantTotal}}
		if wantDrama > 0 {
			wantGenres = append(wantGenres, core.FacetValue{Key: "Drama", Count: wantDrama})
		}
		if err != nil || !ok || !reflect.DeepEqual(genres, wantGenres) {
			t.Fatalf("gated genres=%v, used tally=%v, err=%v, want %v", genres, ok, err, wantGenres)
		}
		drama := filter
		drama.Genres = []string{"Drama"}
		where, args, err = c.browseWhere(measured, drama)
		if err != nil {
			t.Fatal(err)
		}
		if total, ok, err := c.tallyTotal(measured, drama, where, args); err != nil || !ok || total != wantDrama {
			t.Fatalf("exact genre total=%d, used tally=%v, err=%v, want %d", total, ok, err, wantDrama)
		}
		if !pg || !checkPlan {
			return
		}
		plans := 0
		for _, stmt := range stats.Statements() {
			if !strings.Contains(stmt.SQL, "FROM catalog_browse_tally_delta") {
				continue
			}
			if len(stmt.Args) != 1 {
				t.Fatalf("expected one argument set for tally query, got %d", len(stmt.Args))
			}
			plan := explainPlanLines(t, ctx, c, stmt.SQL, stmt.Args[0]...)
			keySeek := func(_, cond string) bool { return strings.Contains(cond, "key =") }
			if !postgresIndexSeek(plan, "catalog_titles title", keySeek) {
				t.Fatalf("tally correction did not seek the exception title by key:\n%s", plan)
			}
			if strings.Contains(stmt.SQL, "SELECT genre AS value") &&
				!postgresIndexSeek(plan, "catalog_genres pair", keySeek) && !genreBitmap.MatchString(plan) {
				t.Fatalf("genre correction did not seek the exception title's genres by key:\n%s", plan)
			}
			plans++
		}
		if plans != 3 {
			t.Fatalf("explained %d tally queries, want 3", plans)
		}
	}
	check(1, 0, false)
	now = airAt.Add(2 * time.Hour)
	check(2, 1, true)
	if _, err := c.foldLibraryTallies(ctx); err != nil {
		t.Fatal(err)
	}
	check(2, 1, false)
}

func TestTallyUnairedAiringDoesNotWaitForTitleWriter(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL title row locks")
	}
	now := time.Unix(horizonOf(t, c), 0).UTC()
	c.SetNow(func() time.Time { return now })
	key := core.ShowKey(1)
	earlier := now.Add(-72 * time.Hour).Unix()
	if _, err := c.db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS availability_releases(rating_key BIGINT NOT NULL, state TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable)
 VALUES(?,'show','Series','Series',?,1)`, key, earlier); err != nil {
		t.Fatal(err)
	}
	held, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()
	if _, err := held.ExecContext(ctx, `SELECT key FROM catalog_titles WHERE key=? FOR UPDATE`, key); err != nil {
		t.Fatal(err)
	}
	airing, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer airing.Rollback()
	// A lock timeout aborts a regression instead of waiting for this test's
	// own transaction. The success condition is the committed queue entry.
	if _, err := airing.ExecContext(ctx, "SET LOCAL lock_timeout='2s'"); err != nil {
		t.Fatal(err)
	}
	// A released season changes both the listing's evidence and the
	// deferred summary. An episode insert would first lock the parent
	// to copy its sort title, before reaching the trigger under test.
	if _, err := airing.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,sort_title,show_key,season,released_ts,browsable)
 VALUES(?,'season','Season','Season',?,1,?,1)`, core.SeasonKey(1, 1), key, earlier); err != nil {
		t.Fatal(err)
	}
	if err := airing.Commit(); err != nil {
		t.Fatal(err)
	}
	check := func(wantQueue, wantMarker int) {
		t.Helper()
		var queue, marker int
		if err := c.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM catalog_tally_unaired_pending),
 (SELECT COUNT(*) FROM catalog_tally_unaired WHERE key=?)`, key).Scan(&queue, &marker); err != nil || queue != wantQueue || marker != wantMarker {
			t.Fatalf("queue=%d marker=%d err=%v, want %d/%d", queue, marker, err, wantQueue, wantMarker)
		}
		f := core.Filter{Type: core.TypeShow, GateShowAired: true, ShowGateCutoff: now.Add(-24 * time.Hour).Unix(), GateNow: now.Unix()}
		where, args, err := c.browseWhere(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		var listed int
		if err := c.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM catalog_titles t WHERE "+where, args...).Scan(&listed); err != nil || listed != 1 {
			t.Fatalf("listed shows=%d, err=%v, want 1", listed, err)
		}
		if n, ok, err := c.tallyTotal(ctx, f, where, args); err != nil || !ok || n != 1 {
			t.Fatalf("gated shows=%d, tally=%v, err=%v, want 1", n, ok, err)
		}
	}
	check(1, 1)
	if n, err := c.foldUnairedRestages(ctx); err != nil || n != 0 {
		t.Fatalf("fold with held title: %d, %v", n, err)
	}
	if err := held.Commit(); err != nil {
		t.Fatal(err)
	}
	if n, _, err := c.settleTallyPending(ctx); err != nil || n != 1 {
		t.Fatalf("fold after release: %d, %v", n, err)
	}
	check(0, 0)
}

// Before ANALYZE (notably during restore), GROUP BY can make SQLite walk
// every title of a type for each changed series. Explain the installed
// trigger statements with a representative NEW/OLD row.
func TestSQLiteUnairedRestageSeeksOneShow(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite airing triggers")
	}
	for _, op := range []string{"insert", "update", "delete"} {
		var ddl string
		if err := db.QueryRowContext(t.Context(), "SELECT sql FROM sqlite_schema WHERE name=?", "catalog_tally_unaired_aired_"+op).Scan(&ddl); err != nil {
			t.Fatal(err)
		}
		_, body, ok := strings.Cut(ddl, "BEGIN ")
		if !ok {
			t.Fatalf("missing trigger body for %s", op)
		}
		body = strings.NewReplacer("NEW.key", "123", "OLD.key", "123", "NEW.aired_at", "1234567890").Replace(body)
		probes := 0
		for stmt := range strings.SplitSeq(body, ";") {
			if !strings.Contains(stmt, "FROM catalog_titles t ") {
				continue
			}
			probes++
			plan := explainQueryPlan(t, db, stmt)
			if !strings.Contains(plan, "SEARCH t USING INTEGER PRIMARY KEY (rowid=?)") || strings.Contains(plan, "SCAN t ") {
				t.Errorf("%s: expected a single rowid probe for the changed show:\n%s\n%s", op, stmt, plan)
			}
		}
		if probes != 12 {
			t.Errorf("%s: checked %d title probes, want six additions and six removals", op, probes)
		}
	}
}
