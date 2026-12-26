package catalog

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func waitSearchIndex(t *testing.T, c *Catalog, ctx context.Context) {
	t.Helper()
	if c.searchIndex(ctx, true) != nil {
		return
	}
	c.searchIx.mu.Lock()
	building := c.searchIx.building
	c.searchIx.mu.Unlock()
	if building != nil {
		<-building
	}
	if c.searchIx.ix.Load() == nil {
		t.Fatal("search index unavailable")
	}
}

func TestLexiconWordsJoinAndFold(t *testing.T) {
	got := map[string]string{}
	for _, w := range lexiconWords("Spider-Man: Far From Home — Amélie's S.W.A.T. (2019)") {
		got[w.key] = w.surface
	}
	want := map[string]string{
		"spiderman": "spider-man", "spider": "spider", "man": "man", "far": "far", "from": "from", "home": "home",
		"amelies": "amélie's", "amelie": "amélie", "swat": "s.w.a.t", "2019": "2019",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("lexiconWords = %v, want %v", got, want)
	}
}

func TestEditDistanceCountsTranspositions(t *testing.T) {
	var scratch []int
	for _, tt := range []struct {
		a, b string
		max  int
		want int
	}{
		{"guilded", "gilded", 2, 1}, // insertion
		{"gildd", "gilded", 2, 1},   // deletion
		{"gidled", "gilded", 2, 1},  // transposition
		{"gelded", "gilded", 2, 1},  // substitution
		{"matirx", "matrix", 1, 1},  // transposition
		{"abcdef", "uvwxyz", 2, 3},  // gives up past max
		{"gilded", "gilded", 2, 0},
		{"amelie", "amelies", 1, 1},
	} {
		if got := editDistance([]rune(tt.a), []rune(tt.b), tt.max, &scratch); got != tt.want {
			t.Errorf("editDistance(%q, %q, %d) = %d, want %d", tt.a, tt.b, tt.max, got, tt.want)
		}
	}
}

func TestLexiconNearIsBoundedAndOrdered(t *testing.T) {
	b := newLexiconBuilder()
	b.addTitle("The Gilded Age")
	b.addTitle("The Gilded Cage")
	b.addTitle("Guided Tour")
	b.addTitle("Builder")
	lx := b.build()
	got := lx.near("guilded", 2, 4)
	var keys []string
	for _, m := range got {
		keys = append(keys, fmt.Sprintf("%s:%d", lx.key(m.idx), m.dist))
	}
	// gilded and guided are each one edit away; gilded is in more titles.
	if len(keys) < 2 || keys[0] != "gilded:1" || keys[1] != "guided:1" {
		t.Fatalf("near(guilded) = %v", keys)
	}
	if got := lx.near("gilded", 0, 4); got != nil {
		t.Fatalf("distance 0 should not search: %v", got)
	}
}

func TestSpellDistanceLeavesShortWordsAndNumbers(t *testing.T) {
	for word, want := range map[string]int{"it": 0, "up": 0, "age": 0, "1917": 0, "2049": 0, "gild": 1, "matirx": 1, "guilded": 2, "r2d2": 1} {
		if got := spellDistance(word); got != want {
			t.Errorf("spellDistance(%q) = %d, want %d", word, got, want)
		}
	}
}

func spellTestCatalog(t *testing.T) (*Catalog, context.Context) {
	t.Helper()
	c, ctx := coldSpellTestCatalog(t)
	waitSearchIndex(t, c, ctx)
	return c, ctx
}

func coldSpellTestCatalog(t *testing.T) (*Catalog, context.Context) {
	t.Helper()
	c := newChunkTestCatalog(t)
	ctx := context.Background()
	c.SetNow(func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) })
	titles := []core.Title{
		{Key: core.ShowKey(1), Type: core.TypeShow, Title: "The Gilded Age", Year: 2022, Popularity: 50},
		{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Guided Missiles", Year: 2001, Popularity: 5},
		{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "Amélie", OriginalTitle: "Le Fabuleux Destin d'Amélie Poulain", Year: 2001, Popularity: 40},
		{Key: core.MovieKey(4), Type: core.TypeMovie, Title: "Spider-Man", Year: 2002, Popularity: 80},
		{Key: core.MovieKey(5), Type: core.TypeMovie, Title: "Star Wars: Episode IV - A New Hope", AlternativeTitles: []string{"Star Wars"}, Year: 1977, Popularity: 90},
		{Key: core.MovieKey(6), Type: core.TypeMovie, Title: "The Matrix", Year: 1999, Popularity: 85},
		{Key: core.MovieKey(7), Type: core.TypeMovie, Title: "Schindler's List", Year: 1993, Popularity: 60},
		{Key: core.MovieKey(8), Type: core.TypeMovie, Title: "It", Year: 2017, Popularity: 70},
		{Key: core.MovieKey(9), Type: core.TypeMovie, Title: "Up", Year: 2009, Popularity: 75},
		{Key: core.MovieKey(10), Type: core.TypeMovie, Title: "1917", Year: 2019, Popularity: 65},
		{Key: core.ShowKey(11), Type: core.TypeShow, Title: "Shōgun", Year: 2024, Popularity: 55},
		{Key: core.MovieKey(12), Type: core.TypeMovie, Title: "Sousou no Frieren", AlternativeTitles: []string{"Frieren: Beyond Journey's End"}, Year: 2023, Popularity: 30},
		{Key: core.MovieKey(13), Type: core.TypeMovie, Title: "The Gilded Cage", Year: 2013, Popularity: 2},
	}
	for i := range titles {
		titles[i].Released = time.Date(titles[i].Year, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	return c, ctx
}

func searchTitles(t *testing.T, c *Catalog, ctx context.Context, q string) []string {
	t.Helper()
	got, err := c.Search(ctx, q, nil, 10)
	if err != nil {
		t.Fatalf("Search(%q): %v", q, err)
	}
	out := make([]string, len(got))
	for i, g := range got {
		out[i] = g.Title
	}
	return out
}

func TestSearchRecoversMisspellings(t *testing.T) {
	c, ctx := spellTestCatalog(t)
	for _, tt := range []struct{ q, want string }{
		{"The Guilded Age", "The Gilded Age"}, // the owner's report: an inserted letter
		{"the gildd age", "The Gilded Age"},   // a missing letter
		{"the gidled age", "The Gilded Age"},  // swapped letters
		{"the gelded age", "The Gilded Age"},  // a wrong letter
		{"matirx", "The Matrix"},
		{"the matirx", "The Matrix"},
		{"amelie", "Amélie"},         // accent
		{"Amelie Poulain", "Amélie"}, // accent, original title
		{"spiderman", "Spider-Man"},  // hyphen
		{"spider man", "Spider-Man"}, // hyphen as a space
		{"starwars", "Star Wars: Episode IV - A New Hope"},
		{"star wars episode iv", "Star Wars: Episode IV - A New Hope"}, // punctuation
		{"new hope star wars", "Star Wars: Episode IV - A New Hope"},   // word order
		{"schindlers list", "Schindler's List"},                        // apostrophe
		{"shogun", "Shōgun"},
		{"freiren", "Sousou no Frieren"},           // alternative title words
		{"The Guilded Age 2022", "The Gilded Age"}, // with a year
	} {
		got := searchTitles(t, c, ctx, tt.q)
		if len(got) == 0 || got[0] != tt.want {
			t.Errorf("Search(%q) = %v, want %q first", tt.q, got, tt.want)
		}
	}
}

func TestSearchFoldsCaseAndAccents(t *testing.T) {
	c, ctx := spellTestCatalog(t)
	for _, group := range [][]string{
		{"amelie", "Amélie", "AMÉLIE", "Amelie"},
		{"the gilded age", "The Gilded Age", "THE GILDED AGE"},
		{"shogun", "Shōgun", "SHŌGUN"},
	} {
		want := searchTitles(t, c, ctx, group[0])
		if len(want) == 0 {
			t.Fatalf("Search(%q) found nothing", group[0])
		}
		for _, q := range group[1:] {
			if got := searchTitles(t, c, ctx, q); !slices.Equal(got, want) {
				t.Errorf("Search(%q) = %v, want the order of %q: %v", q, got, group[0], want)
			}
		}
	}
}

func TestSearchSpellingKeepsLiteralAndShortQueriesPrecise(t *testing.T) {
	c, ctx := spellTestCatalog(t)
	for _, tt := range []struct {
		q    string
		want []string
	}{
		{"The Gilded Age", []string{"The Gilded Age"}},
		{"Gilded", []string{"The Gilded Age", "The Gilded Cage"}},
		{"It", nil}, // checked below: It first
		{"Up", nil},
		{"1917", []string{"1917"}},
		{"1918", []string{}},
		{"Ip", []string{}},
		{"qwzxv", []string{}},
		{"Guided", []string{"Guided Missiles"}},
	} {
		got := searchTitles(t, c, ctx, tt.q)
		if tt.want == nil {
			if len(got) == 0 || got[0] != tt.q {
				t.Errorf("Search(%q) = %v, want %q first", tt.q, got, tt.q)
			}
			continue
		}
		if len(got) == 0 && len(tt.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("Search(%q) = %v, want %v", tt.q, got, tt.want)
		}
	}
}

func TestSearchSpellingRanksLiteralBeforeCorrected(t *testing.T) {
	c, ctx := spellTestCatalog(t)
	// "Guilded Lily" holds the typed word literally: it stays first, and a
	// literal hit means a known word is not "corrected" away.
	extra := core.Title{Key: core.MovieKey(20), Type: core.TypeMovie, Title: "Guilded Lily", Year: 2020, Popularity: 1, Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err := c.upsertMany(ctx, []core.Title{extra}, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	c.searchIx.ix.Store(nil) // rebuild with the new title
	waitSearchIndex(t, c, ctx)
	got := searchTitles(t, c, ctx, "guilded")
	if len(got) == 0 || got[0] != "Guilded Lily" {
		t.Fatalf("Search(guilded) = %v, want the literal match first", got)
	}
}

func TestSearchIndexRefreshesAfterWrites(t *testing.T) {
	c, ctx := spellTestCatalog(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	if got := searchTitles(t, c, ctx, "The Guilded Age"); len(got) == 0 {
		t.Fatal("search index not built")
	}
	late := core.Title{Key: core.MovieKey(30), Type: core.TypeMovie, Title: "Oppenheimer", Year: 2023, Popularity: 9, Released: time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err := c.upsertMany(ctx, []core.Title{late}, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	// Within the refresh interval the old index serves, and the new title is
	// searchable at once (misspelt too) from the titles written since.
	if got := searchTitles(t, c, ctx, "Openheimer"); len(got) == 0 || got[0] != "Oppenheimer" {
		t.Fatalf("fresh Search(Openheimer) = %v", got)
	}
	now = now.Add(searchIndexRefresh)
	c.searchIndex(ctx, false)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if ix := c.searchIx.ix.Load(); ix != nil && ix.lx.find("oppenheimer") >= 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("search index did not rebuild after a write")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := searchTitles(t, c, ctx, "Openheimer"); len(got) == 0 || got[0] != "Oppenheimer" {
		t.Fatalf("Search(Openheimer) = %v", got)
	}
	c.searchIx.freshMu.Lock()
	n := len(c.searchIx.fresh)
	c.searchIx.freshMu.Unlock()
	if n != 0 {
		t.Fatalf("%d fresh titles kept after the rebuild that holds them", n)
	}
}

func TestSearchSpellingTypeFilterAndUnfiltered(t *testing.T) {
	c, ctx := spellTestCatalog(t)
	got, err := c.Search(ctx, "The Guilded Age", []core.MediaType{core.TypeMovie}, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range got {
		if g.Type != core.TypeMovie {
			t.Fatalf("type filter leaked %v", g)
		}
	}
	all, err := c.SearchAll(ctx, "The Guilded Age", nil, 10)
	if err != nil || len(all) == 0 || all[0].Title != "The Gilded Age" {
		t.Fatalf("SearchAll = %v, %v", all, err)
	}
}

// A franchise's name finds its films, whose own titles never say it, and
// ranks them above a person of that name and an obscure film called
// exactly that.
func TestSearchFranchiseNameFindsItsFilms(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := context.Background()
	c.SetNow(func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) })
	titles := []core.Title{
		{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Dr. No", Year: 1962, Popularity: 15, VoteCount: 4273, CollectionID: 645, CollectionName: "James Bond Collection"},
		{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Skyfall", Year: 2012, Popularity: 17, VoteCount: 16622, CollectionID: 645, CollectionName: "James Bond Collection"},
		{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "Goldfinger", Year: 1964, Popularity: 12, VoteCount: 4188, CollectionID: 645, CollectionName: "James Bond Collection"},
		{Key: core.MovieKey(4), Type: core.TypeMovie, Title: "James Bond", Year: 2015, Popularity: 1, VoteCount: 3},
		{Key: core.MovieKey(5), Type: core.TypeMovie, Title: "Roger & Me", Year: 1989, Popularity: 6, VoteCount: 600},
		{Key: core.MovieKey(6), Type: core.TypeMovie, Title: "Bond Street", Year: 1948, Popularity: 1, VoteCount: 10},
		// A collection of one film is not a franchise.
		{Key: core.MovieKey(7), Type: core.TypeMovie, Title: "Lone Film", Year: 2000, Popularity: 3, VoteCount: 50, CollectionID: 900, CollectionName: "Solo Saga Collection"},
	}
	for i := range titles {
		titles[i].Released = time.Date(titles[i].Year, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	waitSearchIndex(t, c, ctx)
	// Case never changes the order: most people type in lower case.
	lower := searchTitles(t, c, ctx, "james bond")
	for _, q := range []string{"James Bond", "JAMES BOND", "jAmEs BoNd"} {
		if got := searchTitles(t, c, ctx, q); !slices.Equal(got, lower) {
			t.Errorf("Search(%q) = %v, want the order of %q: %v", q, got, "james bond", lower)
		}
	}
	for _, q := range []string{"james bond", "James Bond", "jamesbond", "james bo"} {
		got := searchTitles(t, c, ctx, q)
		if len(got) < 3 {
			t.Fatalf("Search(%q) = %v, want the Bond films", q, got)
		}
		films := map[string]bool{"Dr. No": true, "Skyfall": true, "Goldfinger": true}
		for _, title := range got[:3] {
			if !films[title] {
				t.Errorf("Search(%q) = %v, want the three Bond films first", q, got)
				break
			}
		}
		if got[0] != "Skyfall" {
			t.Errorf("Search(%q) = %v, want the best-known film first", q, got)
		}
	}
	// A single word of the franchise's name is not the franchise.
	if got := searchTitles(t, c, ctx, "bond"); len(got) > 0 && got[0] != "Bond Street" && got[0] != "James Bond" {
		t.Errorf("Search(bond) = %v, want titles holding the word first", got)
	}
	if got := searchTitles(t, c, ctx, "solo saga"); len(got) != 0 {
		t.Errorf("Search(solo saga) = %v, a one-film collection is not a franchise", got)
	}
}

func TestPrepareSearchPublishesLocalAndTailIndexes(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	if _, err := writeTailFile(dir, testTail(t), 1); err != nil {
		t.Fatal(err)
	}
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, nil, WithTailIndex(dir, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.PrepareSearch(ctx); err != nil {
		t.Fatal(err)
	}
	if c.searchIx.ix.Load() == nil || !c.TailStatus().Ready {
		t.Fatal("search indexes were not published before startup returned")
	}
}

func TestShortChildLookupFollowsVisibilityAndKeepsLiteralMatch(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	episode := core.EpisodeKey(8, 1, 1)
	if err := c.upsertMany(ctx, []core.Title{
		{Key: core.ShowKey(8), Type: core.TypeShow, Title: "Fixture", Released: released},
		{Key: episode, Type: core.TypeEpisode, ShowKey: core.ShowKey(8), Title: "Aspen", Season: 1, Episode: 1, Released: released, AlternativeTitles: []string{"Aspen alternate"}},
		{Key: core.EpisodeKey(8, 1, 2), Type: core.TypeEpisode, ShowKey: core.ShowKey(8), Title: "Space", Season: 1, Episode: 2, Released: released, Adult: true},
	}, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.PrepareSearch(ctx); err != nil {
		t.Fatal(err)
	}
	ctx = WithReadWaitBudget(ctx, 0)
	summary := core.WithSearchSummaryFacts(ctx)
	projected := core.WithSearchCandidates(summary, &core.SearchCandidates{})
	for _, tc := range []struct {
		ctx   context.Context
		count int
	}{{projected, 0}, {summary, 1}, {ctx, 1}} {
		got, err := c.Search(tc.ctx, "Sp", []core.MediaType{core.TypeEpisode}, 12)
		if err != nil || len(got) != 1 || got[0].Key != episode || got[0].ShowTitle != "Fixture" || len(got[0].AlternativeTitles) != tc.count {
			t.Fatalf("short season/episode search = %v, %v", got, err)
		}
	}
}

func TestShortChildIndexKeepsAlternateTitlesAndRankOrder(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	for _, stmt := range []string{
		`INSERT INTO catalog_titles(key,type,title,original_title,popularity,adult) VALUES
		 (1,'episode','Harbor','Azure',5,0), (2,'episode','Harbor','',10,0),
		 (3,'episode','Harbor','',10,0), (4,'season','Harbor','',20,0),
		 (5,'episode','Harbor','',30,1), (6,'episode','Harbor','',30,0),
		 (7,'movie','Harbor','',30,0)`,
		`INSERT INTO catalog_alt_titles(key,title) VALUES
		 (1,'Quartz'), (1,'Quartz Wren'), (4,'Quartz'),
		 (5,'Quartz'), (6,'Quartz'), (7,'Quartz')`,
		`INSERT INTO catalog_identity_alias(old_key,canonical_key) VALUES (6,2)`,
	} {
		if _, err := c.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	ix, err := c.buildShortChildIndex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query    string
		seasons  bool
		episodes bool
		want     []core.RatingKey
	}{
		{"Ha", false, true, []core.RatingKey{2, 3, 1}},
		{"Az", false, true, []core.RatingKey{1}},
		{"Qu", false, true, []core.RatingKey{1}},
		{"Wr", false, true, []core.RatingKey{1}},
		{"Qu", true, true, []core.RatingKey{4, 1}},
	} {
		if got, usable := ix.candidates(tc.query, tc.seasons, tc.episodes); !usable || !slices.Equal(got, tc.want) {
			t.Errorf("%q (seasons=%t, episodes=%t): got %v (usable=%t), want %v", tc.query, tc.seasons, tc.episodes, got, usable, tc.want)
		}
	}
}

func TestShortHeadsKeepRankedCandidates(t *testing.T) {
	ix := testTail(t).ix
	queries := []string{"b", "bl", "l", "cl", "c", "z"}
	before := make([][]indexHit, len(queries))
	for i, query := range queries {
		before[i] = ix.search(parseSearchQuery(query), true, true, 10)
	}
	ix.buildShortHeads()
	for i, query := range queries {
		if got := ix.search(parseSearchQuery(query), true, true, 10); !slices.Equal(got, before[i]) {
			t.Errorf("query %q changed ranking: %v, want %v", query, got, before[i])
		}
	}
}

func TestShortChildSnapshotRejectsStaleRevision(t *testing.T) {
	name := filepath.Join(t.TempDir(), shortChildSnapshotName)
	ix := make(shortChildIndex)
	key := core.EpisodeKey(8, 1, 1)
	ix.addName("Aspen", false, key)
	if err := writeShortChildSnapshot(name, shortChildSnapshot{Revision: 7, Heads: ix}); err != nil {
		t.Fatal(err)
	}
	if got, _ := readShortChildSnapshot(name, 7).candidates("Sp", false, true); !slices.Equal(got, []core.RatingKey{key}) {
		t.Fatalf("snapshot restored %v", got)
	}
	if got := readShortChildSnapshot(name, 8); got != nil {
		t.Fatal("accepted a stale short search snapshot")
	}
}

func TestSearchLocalBrowseUsesStoredSourceMembership(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := core.WithSearchLocalOnly(t.Context())
	title := core.Title{Key: core.MovieKey(41), IDs: core.IDs{TMDB: 41}, Type: core.TypeMovie, Title: "City at Night", Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err := c.upsert(ctx, title, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, "INSERT INTO libraries_catalogue_members(source_id,key) VALUES ('fixture-source',?)", title.Key); err != nil {
		t.Fatal(err)
	}
	c.SetCatalogueSourceLoader(func(context.Context, []string) error {
		t.Fatal("local search attempted to load a catalogue source")
		return nil
	})
	page, err := c.Browse(ctx, core.BrowseQuery{
		Filter: core.Filter{Type: core.TypeMovie, LocalOnly: true, IncludeKeys: []core.RatingKey{title.Key}, CatalogueSources: []string{"fixture-source"}},
		Limit:  1, NoTotal: true, Sort: core.SortKey,
	})
	if err != nil || len(page.Items) != 1 || page.Items[0].Key != title.Key {
		t.Fatalf("local source search = %+v, %v", page, err)
	}
}

func TestShortLiteralMigrationRepairsPendingTitles(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("SQLite short literal FTS")
	}
	title := core.Title{Key: core.MovieKey(23), Type: core.TypeMovie, Title: "Before"}
	if err := c.upsert(ctx, title, upsertOpts{}); err != nil {
		t.Fatal(err)
	}
	// Plain SQL uses the pending fallback. The upgrade materializes it
	// without requiring a catalogue worker or a search request.
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET title='After' WHERE key=?`, int64(title.Key)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE component='catalog_short_literal' AND version=4`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, c.db); err != nil {
		t.Fatal(err)
	}
	var indexed, pending int
	if err := c.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM catalog_title_short_fts WHERE catalog_title_short_fts MATCH ?),
		(SELECT COUNT(*) FROM catalog_title_short_pending)`, literalSearchKey("After")).Scan(&indexed, &pending); err != nil {
		t.Fatal(err)
	}
	if indexed != 1 || pending != 0 {
		t.Fatalf("indexed=%d pending=%d, want 1 and 0", indexed, pending)
	}
}

func TestColdTitlePickerMatchesTitleIndex(t *testing.T) {
	c, ctx := coldSpellTestCatalog(t)
	// PostgreSQL builds its stored search indexes after startup. Complete
	// that work while keeping the in-memory title snapshot cold.
	c.RunPostgresStoredLexicon(t.Context())
	if ready, err := c.StoredSearchReady(ctx); err != nil || !ready {
		t.Fatal("stored search is still pending after the fixture upgrade")
	}
	ctx = core.WithLocalResponse(core.WithExplicitSearch(ctx))
	queries := []string{"star", "star wars", "starwars", "new hope star wars", "the gilded", "the guilded age", "the gildd age", "matirx", "amelie", "Amelie Poulain", "spider man", "shogun", "freiren", "The Guilded Age 2022", "up", "1917", "unknown"}
	got := make(map[string][]string)
	for _, q := range queries {
		got[q] = searchTitles(t, c, WithTitlePicker(ctx), q)
		if c.searchIndexBuilding() || c.searchIx.ix.Load() != nil {
			t.Fatalf("title picker %q started a catalogue-wide search snapshot", q)
		}
	}
	waitSearchIndex(t, c, ctx)
	for _, q := range queries {
		want := searchTitles(t, c, ctx, q)
		if !slices.Equal(got[q], want) {
			t.Errorf("picker %q = %v, title index = %v", q, got[q], want)
		}
	}
}

func TestSQLiteTitlePickerSeeksRankedPostings(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("SQLite picker postings")
	}
	ctx := core.WithLocalResponse(core.WithExplicitSearch(t.Context()))
	if ready, err := c.StoredSearchReady(ctx); err != nil || !ready || !c.storedRankReady(ctx) {
		t.Fatal("stored posting ranks are pending")
	}
	const pageSize = 20
	const window = 4 * pageSize
	types := []core.MediaType{core.TypeMovie}
	released := c.now().Add(-365 * 24 * time.Hour)
	var titles []core.Title
	for i := range storedPostingCompleteRead + 1 {
		titles = append(titles, core.Title{
			Key:               core.MovieKey(int64(i + 1)),
			Type:              core.TypeMovie,
			Title:             fmt.Sprintf("Star Light %d", i),
			OriginalTitle:     fmt.Sprintf("Starshine %d", i),
			AlternativeTitles: []string{fmt.Sprintf("Starlight %d", i)},
			Released:          released,
			Popularity:        float64(500 - i),
		})
	}
	// This matches the short driver h:sta without belonging to the target range.
	if err := c.upsert(ctx, core.Title{
		Key: core.MovieKey(900), Type: core.TypeMovie, Title: "Station", Released: released, Popularity: 1000,
	}, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, wantCount int) {
		t.Helper()
		arms, err := c.titlePostingArms(ctx, parseSearchQuery("star"), types, false, false, false)
		if err != nil {
			t.Fatal(err)
		}
		// The first four matches fail admission. Each arm must spend its
		// prefix on distinct admitted keys even when their names overlap.
		visible := "t.key>? AND t.adult=0"
		visibleArgs := []any{core.MovieKey(4)}
		original := c.renderStoredPostingRanks(ctx, arms, visible, visibleArgs, window, false)
		picker := c.renderPostingRanks(ctx, arms, visible, visibleArgs, window, false, true)
		if strings.Contains(picker.sql, "posting_hits") ||
			strings.Count(picker.sql, "picker_postings AS MATERIALIZED") != strings.Count(picker.sql, "picker_cutoff AS MATERIALIZED") ||
			!strings.Contains(picker.sql, "picker_cutoff AS MATERIALIZED") ||
			!strings.Contains(picker.sql, "p.gram=? AND p.tier=?") {
			t.Fatalf("picker did not reuse short ranges and seek ranked tiers: %s", picker.sql)
		}
		want, err := c.readLexemeRankSource(ctx, original.groupTitles(), UnmatchedTitleName, window)
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.readLexemeRankSource(ctx, picker.groupTitles(), UnmatchedTitleName, window)
		if err != nil || len(got) != wantCount || !slices.Equal(got, want) {
			t.Fatalf("picker ranks = %+v, want %d hits matching %+v, error = %v", got, wantCount, want, err)
		}
		for _, hit := range got {
			if hit.Key <= core.MovieKey(4) || hit.Key == core.MovieKey(900) {
				t.Fatalf("picker admitted unexpected key %v", hit.Key)
			}
		}
		page, err := c.Search(WithTitlePicker(ctx), "star", types, pageSize)
		if err != nil || len(page) != pageSize {
			t.Fatalf("picker returned %d titles, want %d, error = %v", len(page), pageSize, err)
		}
	}
	const firstBatch = 25
	if err := c.upsertMany(ctx, titles[:firstBatch], upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	t.Run("short ranges", func(t *testing.T) { check(t, firstBatch-4) })
	if err := c.upsertMany(ctx, titles[firstBatch:], upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	t.Run("common ranges", func(t *testing.T) { check(t, window) })
}
