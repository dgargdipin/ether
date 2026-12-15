package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// slowTMDB answers movie details only when released.
type slowTMDB struct {
	TMDB
	release chan struct{}
	calls   atomic.Int64
}

func (s *slowTMDB) MovieDetails(ctx context.Context, id int64) (*tmdb.MovieDetails, error) {
	s.calls.Add(1)
	select {
	case <-s.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &tmdb.MovieDetails{Movie: tmdb.Movie{ID: id, Title: "Fresh", ReleaseDate: "2001-01-01"}}, nil
}

// A read never waits on TMDB for stored details, waits at most hydrateWait
// for a title with none, and the detached fetch still lands in the mirror.
func TestReadsDoNotWaitOnSlowMetadata(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	slow := &slowTMDB{release: make(chan struct{})}
	c, err := New(db, slow, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	stale, summary := core.MovieKey(1), core.MovieKey(2)
	for _, key := range []core.RatingKey{stale, summary} {
		if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: key.TMDB()}, Title: "Stored", Released: now.AddDate(0, -1, 0)}, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET detail=1, detail_at=? WHERE key=?`, now.Add(-48*time.Hour).Unix(), int64(stale)); err != nil {
		t.Fatal(err)
	}

	got, err := c.Get(ctx, stale)
	if err != nil || got.Title != "Stored" {
		t.Fatalf("stale read = %+v, %v", got, err)
	}

	got, err = c.Get(ctx, summary)
	if err != nil || got.Title != "Stored" {
		t.Fatalf("summary read = %+v, %v", got, err)
	}

	close(slow.release)
	c.WaitRefreshes()
	for _, key := range []core.RatingKey{stale, summary} {
		if got, err := c.Get(ctx, key); err != nil || got.Title != "Fresh" {
			t.Fatalf("after refresh %s = %+v, %v", key, got, err)
		}
	}
	if n := slow.calls.Load(); n != 2 {
		t.Fatalf("TMDB calls = %d, want one per title", n)
	}
}

// Concurrent readers of one title share a single refresh.
func TestConcurrentReadsShareOneRefresh(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	slow := &slowTMDB{release: make(chan struct{})}
	c, err := New(db, slow, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	key := core.MovieKey(7)
	if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: 7}, Title: "Stored", Released: now.AddDate(0, -1, 0)}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET detail=1, detail_at=? WHERE key=?`, now.Add(-48*time.Hour).Unix(), int64(key)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	for range 20 {
		go func() {
			_, _ = c.Get(ctx, key)
			done <- struct{}{}
		}()
	}
	for range 20 {
		<-done
	}
	close(slow.release)
	c.WaitRefreshes()
	if n := slow.calls.Load(); n != 1 {
		t.Fatalf("TMDB calls = %d, want 1", n)
	}
}

// The trigram index agrees with a literal substring scan using each dialect's
// title case folding.
func TestTitleSearchIndexMatchesLike(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	pg := store.DialectOf(db) == store.Postgres
	if pg && !c.pgSearchReady.Load() {
		ready, err := c.ensurePostgresSearchIndexes(ctx)
		if err != nil || !ready {
			t.Fatalf("prepare Unicode title search: ready=%v err=%v", ready, err)
		}
		c.pgSearchReady.Store(true)
	}
	titles := []string{"Star Wars", "Lone Star", "STARGATE", "Amélie", "AMÉLIE", "The Starling", "Mustard", "Ça", "100% Wolf", "Under_score"}
	for i, name := range titles {
		key := core.MovieKey(int64(i + 1))
		if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: key.TMDB()}, Title: name, Released: now.AddDate(-1, 0, 0)}, true); err != nil {
			t.Fatal(err)
		}
	}
	// Renames keep the index in step.
	if err := c.UpsertTitle(ctx, core.Title{Key: core.MovieKey(7), Type: core.TypeMovie, IDs: core.IDs{TMDB: 7}, Title: "Custard Star", Released: now.AddDate(-1, 0, 0)}, true); err != nil {
		t.Fatal(err)
	}
	// Alternative titles match too, and stay in step through replacement.
	if err := c.UpsertTitle(ctx, core.Title{Key: core.MovieKey(4), Type: core.TypeMovie, IDs: core.IDs{TMDB: 4}, Title: "Amélie", AlternativeTitles: []string{"Le Fabuleux Destin", "Sousou no Frieren"}, Released: now.AddDate(-1, 0, 0)}, true); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertTitle(ctx, core.Title{Key: core.MovieKey(4), Type: core.TypeMovie, IDs: core.IDs{TMDB: 4}, Title: "Amélie", AlternativeTitles: []string{"Sousou no Frieren"}, Released: now.AddDate(-1, 0, 0)}, true); err != nil {
		t.Fatal(err)
	}
	indexedKeys := func(q string) []string {
		cond, args := c.titleMatch("", q)
		return keysWhere(t, db, cond, args)
	}
	matchColumn := func(col string) string {
		if pg {
			col = `ether_search_lower(` + col + `)`
		}
		return col + ` LIKE ? ESCAPE '\'`
	}
	reference := `(` + matchColumn("title") + ` OR ` + matchColumn("original_title") +
		` OR EXISTS (SELECT 1 FROM catalog_alt_titles a WHERE a.key=catalog_titles.key AND ` + matchColumn("a.title") + `))`
	for _, q := range []string{"star", "STAR", "amé", "AMÉ", "élie", "tar", "ard", "% W", "r_s", "zzz", "mus", "frieren", "Fabuleux"} {
		indexed := indexedKeys(q)
		needle := q
		if pg {
			needle = strings.ToLower(needle)
		}
		like := "%" + escapeLike(needle) + "%"
		plain := keysWhere(t, db, reference, []any{like, like, like})
		if strings.Join(indexed, ",") != strings.Join(plain, ",") {
			t.Errorf("%q: index %v, LIKE %v", q, indexed, plain)
		}
	}
	if got := indexedKeys("frieren"); len(got) != 1 {
		t.Fatalf("alternative title search = %v", got)
	}
	if got := indexedKeys("fabuleux"); len(got) != 0 {
		t.Fatalf("a removed alternative title still matches: %v", got)
	}
}

func keysWhere(t *testing.T, db *sql.DB, cond string, args []any) []string {
	t.Helper()
	rows, err := db.Query(`SELECT key FROM catalog_titles WHERE `+cond+` ORDER BY key`, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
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

// The people-name index follows credits as titles are stored and replaced,
// and matches word prefixes.
func TestPeopleNameIndexFollowsCredits(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	store1 := func(key core.RatingKey, cast ...core.Person) {
		t.Helper()
		if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: key.TMDB()}, Title: "Film", Released: now.AddDate(-1, 0, 0), Cast: cast}, true); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET browsable=1 WHERE key=?`, int64(key)); err != nil {
			t.Fatal(err)
		}
	}
	store1(core.MovieKey(1), core.Person{TMDB: 7, Name: "Ringo Starr"}, core.Person{TMDB: 8, Name: "Mustard Plant"})
	store1(core.MovieKey(2), core.Person{TMDB: 7, Name: "Ringo Starr"})
	// MatchPeople returns candidates (a substring match on PostgreSQL);
	// callers keep the names with a word starting with every term.
	names := func(terms ...string) []string {
		t.Helper()
		got, err := c.MatchPeople(ctx, terms, 10)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, m := range got {
			words := strings.Fields(strings.ToLower(m.Name))
			all := true
			for _, term := range terms {
				found := false
				for _, w := range words {
					found = found || strings.HasPrefix(w, term)
				}
				all = all && found
			}
			if all {
				out = append(out, m.Name)
			}
		}
		return out
	}
	if got := names("star"); strings.Join(got, ",") != "Ringo Starr" {
		t.Fatalf("star = %v (word prefixes only)", got)
	}
	if got := names("ringo", "sta"); strings.Join(got, ",") != "Ringo Starr" {
		t.Fatalf("ringo sta = %v", got)
	}
	people, err := c.SearchPeople(ctx, []string{"ringo"}, 10)
	if err != nil || len(people) != 1 || people[0].TMDB != 7 || people[0].Name != "Ringo Starr" {
		t.Fatalf("SearchPeople = %+v, %v", people, err)
	}
	keys, err := c.PersonCreditKeys(ctx, 7, []core.MediaType{core.TypeMovie}, 10)
	if err != nil || len(keys) != 2 {
		t.Fatalf("credit keys = %v, %v", keys, err)
	}
	if store.DialectOf(db) == store.SQLite {
		mq, margs := c.matchPeopleSQL([]string{"ringo"}, 10)
		mplan := explainQueryPlan(t, db, mq, margs...)
		if !strings.Contains(mplan, "VIRTUAL TABLE INDEX") || !strings.Contains(mplan, "SEARCH p USING INTEGER PRIMARY KEY") || strings.Contains(mplan, "SCAN p") {
			t.Fatalf("MatchPeople plan did not use FTS index:\n%s", mplan)
		}
		cq, cargs := personCreditKeysSQL(7, []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeEpisode}, 10)
		cplan := explainQueryPlan(t, db, cq, cargs...)
		if !strings.Contains(cplan, "catalog_credits_person") || !strings.Contains(cplan, "SEARCH t USING INTEGER PRIMARY KEY") || strings.Contains(cplan, "SCAN cr") || strings.Contains(cplan, "SCAN t") {
			t.Fatalf("PersonCreditKeys plan scanned instead of using indexes:\n%s", cplan)
		}
	}
	// Replacing a title's cast drops a person whose last credit went.
	store1(core.MovieKey(1), core.Person{TMDB: 7, Name: "Ringo Starr"})
	if got := names("mustard"); len(got) != 0 {
		t.Fatalf("uncredited person still found: %v", got)
	}
}

func explainQueryPlan(t *testing.T, db *sql.DB, q string, args ...any) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

// Movies sorted by date added come back in release order (date added is the
// release date), ties broken by key, with unreleased movies left out.
func TestMovieAddedSortIsReleaseOrder(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	released := []time.Time{now.AddDate(-1, 0, 0), now.AddDate(0, -2, 0), now.AddDate(0, -2, 0), now.AddDate(-3, 0, 0), now.AddDate(0, 1, 0)}
	for i, r := range released {
		key := core.MovieKey(int64(i + 1))
		if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: key.TMDB()}, Title: "M", Released: r, Popularity: 50, VoteCount: 1000}, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET browsable=1`); err != nil {
		t.Fatal(err)
	}
	page, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortAdded, Desc: true, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var got []core.RatingKey
	for _, item := range page.Items {
		got = append(got, item.Key)
	}
	want := []core.RatingKey{core.MovieKey(2), core.MovieKey(3), core.MovieKey(1), core.MovieKey(4)}
	if fmt.Sprint(got) != fmt.Sprint(want) || page.Total != 4 {
		t.Fatalf("added order = %v (total %d), want %v", got, page.Total, want)
	}
}

// Library-wide facet counts are served from the last count while a write
// triggers a recount behind the read.
func TestFacetServesLastCountWhileRecounting(t *testing.T) {
	defer func(d time.Duration) { recountEvery = d }(recountEvery)
	recountEvery = 0
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	add := func(id int64, genre string) {
		t.Helper()
		key := core.MovieKey(id)
		if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: "M", Released: now.AddDate(-1, 0, 0), Genres: []string{genre}}, true); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET browsable=1 WHERE key=?`, int64(key)); err != nil {
			t.Fatal(err)
		}
	}
	count := func() map[string]int {
		t.Helper()
		vals, err := c.Facet(ctx, core.TypeMovie, "genre")
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]int{}
		for _, v := range vals {
			out[v.Key] = v.Count
		}
		return out
	}
	add(1, "Drama")
	if got := count(); got["Drama"] != 1 {
		t.Fatalf("first count %v", got)
	}
	add(2, "Drama")
	if got := count(); got["Drama"] != 1 {
		t.Fatalf("stale read recounted inline: %v", got)
	}
	c.WaitRefreshes()
	if got := count(); got["Drama"] != 2 {
		t.Fatalf("recount behind the read missing: %v", got)
	}
}

// A title with nothing stored, read after the request's TMDB budget is spent,
// is not found (pages skip it), never a failure; the fetch still lands.
func TestExhaustedBudgetReadsAreNotFound(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	slow := &slowTMDB{release: make(chan struct{})}
	c, err := New(db, slow, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	reqCtx := WithReadWaitBudget(ctx, 0)
	if _, err := c.Get(reqCtx, core.MovieKey(42)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unstored title with no budget left = %v, want not found", err)
	}
	close(slow.release)
	c.WaitRefreshes()
	if got, err := c.Get(ctx, core.MovieKey(42)); err != nil || got.Title != "Fresh" {
		t.Fatalf("after the background fetch = %+v, %v", got, err)
	}
}

type coldMovieCastTMDB struct {
	TMDB
	calls atomic.Int64
}

func (m *coldMovieCastTMDB) MovieDetails(_ context.Context, id int64) (*tmdb.MovieDetails, error) {
	m.calls.Add(1)
	return &tmdb.MovieDetails{
		Movie:   tmdb.Movie{ID: id, Title: "Cold Movie", ReleaseDate: "2024-05-01"},
		IMDBID:  "tt1234567",
		Runtime: 118,
		Credits: &tmdb.Credits{
			Cast: []tmdb.CastMember{{ID: 101, Name: "Ada Lead", Character: "Hero"}},
			Crew: []tmdb.CastMember{{ID: 202, Name: "Sam Dir", Job: "Director"}},
		},
	}, nil
}

// A cold movie opened as a single-item detail page under NoProviderWait must
// hydrate its TMDB details (cast, directors, IMDb ID) on the first open, while
// non-ColdDetail reads keep serving the stored summary immediately.
func TestColdMovieDetailHydratesCreditsOnFirstOpen(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	provider := &coldMovieCastTMDB{}
	c, err := New(db, provider, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	key := core.MovieKey(9001)
	if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: 9001}, Title: "Cold Movie", Year: 2024, Released: now.AddDate(-1, 0, 0)}, true); err != nil {
		t.Fatal(err)
	}
	local := core.WithLocalResponse(WithReadWaitBudget(ctx, 0))
	got, err := c.Get(core.WithColdDetail(local, key), key)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Cast) != 1 || got.Cast[0].Name != "Ada Lead" || len(got.Directors) != 1 || got.IDs.IMDB != "tt1234567" {
		t.Fatalf("cold movie detail missing credits/ids on first open: %+v", got)
	}
	if provider.calls.Load() != 1 {
		t.Fatalf("MovieDetails calls = %d, want 1", provider.calls.Load())
	}
}
