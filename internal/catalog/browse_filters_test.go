package catalog

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestBrowseFilterNegationAndOperators(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })

	titles := []core.Title{
		{
			Key: core.MovieKey(550), Type: core.TypeMovie, IDs: core.IDs{TMDB: 550},
			Title: "Fjord Harbor", SortTitle: "fjord harbor",
			Year: 1999, Released: time.Date(1999, 10, 15, 0, 0, 0, 0, time.UTC),
			Runtime:       139 * time.Minute,
			Genres:        []string{"Drama", "Thriller"},
			Studios:       []string{"Northlight"},
			Countries:     []string{"United States of America"},
			ContentRating: "R",
			Rating:        8.4,
			Popularity:    60,
			CollectionID:  10,
			Cast:          []core.Person{{TMDB: 287, Name: "Theo Varga", Role: "Alex Mercer"}},
			Directors:     []core.Person{{TMDB: 7467, Name: "Mara Ellison"}},
			Writers:       []core.Person{{TMDB: 7468, Name: "Sasha Petrov"}},
		},
		{
			Key: core.MovieKey(551), Type: core.TypeMovie, IDs: core.IDs{TMDB: 551},
			Title: "Family Fun", SortTitle: "family fun",
			Year: 2020, Released: time.Date(2020, 6, 1, 0, 0, 0, 0, time.UTC),
			Runtime:       95 * time.Minute,
			Genres:        []string{"Family", "Comedy"},
			Studios:       []string{"Sunbeam Studios"},
			Countries:     []string{"Canada"},
			ContentRating: "PG",
			Rating:        7.0,
			Popularity:    40,
			CollectionID:  20,
			Cast:          []core.Person{{TMDB: 301, Name: "Clara Bell", Role: "Mom"}},
			Directors:     []core.Person{{TMDB: 302, Name: "Sam Rivers"}},
			Writers:       []core.Person{{TMDB: 303, Name: "Pat Lane"}},
		},
		{
			Key: core.MovieKey(552), Type: core.TypeMovie, IDs: core.IDs{TMDB: 552},
			Title: "Old Classic", SortTitle: "old classic",
			Year: 1960, Released: time.Date(1960, 1, 1, 0, 0, 0, 0, time.UTC),
			Genres:     []string{"Drama"},
			Rating:     9.0,
			Popularity: 20,
		},
	}
	for _, ti := range titles {
		if err := c.UpsertTitle(ctx, ti, true); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name string
		f    core.Filter
		want []string
	}{
		{
			name: "exclude genre Drama",
			f:    core.Filter{Type: core.TypeMovie, ExcludeGenres: []string{"Drama"}},
			want: []string{"Family Fun"},
		},
		{
			name: "exclude country US",
			f:    core.Filter{Type: core.TypeMovie, ExcludeCountries: []string{"United States of America"}},
			want: []string{"Family Fun", "Old Classic"},
		},
		{
			name: "exclude contentRating R",
			f:    core.Filter{Type: core.TypeMovie, ExcludeContentRatings: []string{"R"}},
			want: []string{"Family Fun", "Old Classic"},
		},
		{
			name: "exclude collection 10",
			f:    core.Filter{Type: core.TypeMovie, ExcludeCollections: []int64{10}},
			want: []string{"Family Fun", "Old Classic"},
		},
		{
			name: "years list",
			f:    core.Filter{Type: core.TypeMovie, Years: []int{1960, 2020}},
			want: []string{"Family Fun", "Old Classic"},
		},
		{
			name: "exclude year 1999",
			f:    core.Filter{Type: core.TypeMovie, ExcludeYears: []int{1999}},
			want: []string{"Family Fun", "Old Classic"},
		},
		{
			name: "maxRating and excludeRatings",
			f:    core.Filter{Type: core.TypeMovie, MaxRating: 8.5, ExcludeRatings: []float64{7.0}},
			want: []string{"Fjord Harbor"},
		},
		{
			name: "exclude runtime 139m",
			f:    core.Filter{Type: core.TypeMovie, ExcludeRuntimes: []time.Duration{139 * time.Minute}},
			want: []string{"Family Fun"},
		},
		{
			name: "credit director positive",
			f:    core.Filter{Type: core.TypeMovie, Credits: []core.CreditFilter{{People: []int64{7467}, Kind: "director"}}},
			want: []string{"Fjord Harbor"},
		},
		{
			name: "credit director queried as cast fails",
			f:    core.Filter{Type: core.TypeMovie, Credits: []core.CreditFilter{{People: []int64{7467}, Kind: "cast"}}},
			want: nil,
		},
		{
			name: "credit cast exclude",
			f:    core.Filter{Type: core.TypeMovie, Credits: []core.CreditFilter{{People: []int64{287}, Kind: "cast", Exclude: true}}},
			want: []string{"Family Fun", "Old Classic"},
		},
		{
			name: "studio filter exclude",
			f:    core.Filter{Type: core.TypeMovie, StudioFilters: []core.StringFilter{{Op: "!=", Value: "North"}}},
			want: []string{"Family Fun", "Old Classic"},
		},
		{
			name: "studio filter begins with",
			f:    core.Filter{Type: core.TypeMovie, StudioFilters: []core.StringFilter{{Op: "<=", Value: "North"}}},
			want: []string{"Fjord Harbor"},
		},
		{
			name: "title exact",
			f:    core.Filter{Type: core.TypeMovie, TitleFilters: []core.StringFilter{{Op: "==", Value: "family fun"}}},
			want: []string{"Family Fun"},
		},
		{
			name: "title not exact",
			f:    core.Filter{Type: core.TypeMovie, TitleFilters: []core.StringFilter{{Op: "!==", Value: "family fun"}}},
			want: []string{"Fjord Harbor", "Old Classic"},
		},
		{
			name: "title does not contain",
			f:    core.Filter{Type: core.TypeMovie, TitleFilters: []core.StringFilter{{Op: "!=", Value: "fjord"}}},
			want: []string{"Family Fun", "Old Classic"},
		},
		{
			name: "title begins with",
			f:    core.Filter{Type: core.TypeMovie, TitleFilters: []core.StringFilter{{Op: "<=", Value: "fam"}}},
			want: []string{"Family Fun"},
		},
		{
			name: "title ends with",
			f:    core.Filter{Type: core.TypeMovie, TitleFilters: []core.StringFilter{{Op: ">=", Value: "harbor"}}},
			want: []string{"Fjord Harbor"},
		},
		{
			name: "released before 2000-01-01 and after 1970-01-01",
			f: core.Filter{
				Type: core.TypeMovie,
				ReleasedFilters: []core.DateFilter{
					{Op: "<<", Unix: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Unix(), SpanDay: true},
					{Op: ">>", Unix: time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC).Unix(), SpanDay: true},
				},
			},
			want: []string{"Fjord Harbor"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page, err := c.Browse(ctx, core.BrowseQuery{Filter: tc.f, Sort: core.SortTitle})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, it := range page.Items {
				got = append(got, it.Title)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v (total=%d)", got, tc.want, page.Total)
			}
			if page.Total != len(tc.want) {
				t.Fatalf("total=%d, want %d", page.Total, len(tc.want))
			}
		})
	}

	// Secondary sorts in SQL (e.g. SortYear desc, then SortRating desc/asc).
	if err := c.UpsertTitle(ctx, core.Title{
		Key: core.MovieKey(553), Type: core.TypeMovie, IDs: core.IDs{TMDB: 553},
		Title: "Matrix", SortTitle: "matrix",
		Year: 1999, Released: time.Date(1999, 3, 31, 0, 0, 0, 0, time.UTC),
		Runtime: 136 * time.Minute, Rating: 9.2, Popularity: 90,
	}, true); err != nil {
		t.Fatal(err)
	}
	pageDesc, err := c.Browse(ctx, core.BrowseQuery{
		Filter:         core.Filter{Type: core.TypeMovie},
		Sort:           core.SortYear,
		Desc:           true,
		SecondarySorts: []core.SortSpec{{Sort: core.SortRating, Desc: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var gotDesc []string
	for _, it := range pageDesc.Items {
		gotDesc = append(gotDesc, it.Title)
	}
	if !slices.Equal(gotDesc, []string{"Family Fun", "Matrix", "Fjord Harbor", "Old Classic"}) {
		t.Fatalf("year:desc,rating:desc got %v", gotDesc)
	}
	pageAsc, err := c.Browse(ctx, core.BrowseQuery{
		Filter:         core.Filter{Type: core.TypeMovie},
		Sort:           core.SortYear,
		Desc:           true,
		SecondarySorts: []core.SortSpec{{Sort: core.SortRating, Desc: false}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var gotAsc []string
	for _, it := range pageAsc.Items {
		gotAsc = append(gotAsc, it.Title)
	}
	if !slices.Equal(gotAsc, []string{"Family Fun", "Fjord Harbor", "Matrix", "Old Classic"}) {
		t.Fatalf("year:desc,rating:asc got %v", gotAsc)
	}

	// Verify EXPLAIN uses indexes for credit/genre/country filters.
	where, args, err := c.browseWhere(ctx, core.Filter{
		Type:             core.TypeMovie,
		ExcludeGenres:    []string{"Drama"},
		ExcludeCountries: []string{"United States of America"},
		Credits:          []core.CreditFilter{{People: []int64{7467}, Kind: "director"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if store.DialectOf(c.db) == store.Postgres {
		rows, err := c.db.QueryContext(ctx, `EXPLAIN SELECT key FROM catalog_titles t WHERE `+where, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var plan strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(line + "\n")
		}
		if plan.Len() == 0 {
			t.Fatal("empty EXPLAIN output on PostgreSQL")
		}
	} else {
		rows, err := c.db.QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT key FROM catalog_titles t WHERE `+where, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var plan strings.Builder
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(detail + "\n")
		}
		p := plan.String()
		if !strings.Contains(p, "catalog_credits_person_kind") {
			t.Fatalf("expected catalog_credits_person_kind in EXPLAIN QUERY PLAN:\n%s", p)
		}
	}
}

func TestUnicodeBrowseFilters(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	seed := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Éclair", Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		CollectionName: "Éclair Saga", Genres: []string{"Éclair"}, Keywords: []string{"Éclair"}, Studios: []string{"Éclair Studio"}}
	if err := c.UpsertTitle(ctx, seed, true); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		filter core.Filter
		total  int
	}{
		{"exclude genre", core.Filter{ExcludeGenres: []string{"éclair"}}, 0},
		{"exclude keyword", core.Filter{ExcludeKeywords: []string{"éclair"}}, 0},
		{"include keyword", core.Filter{Keywords: []string{"éclair"}}, 1},
		{"exact title", core.Filter{TitleFilters: []core.StringFilter{{Op: "==", Value: "éclair"}}}, 1},
		{"prefix title", core.Filter{TitleFilters: []core.StringFilter{{Op: "<=", Value: "écl"}}}, 1},
		{"studio substring", core.Filter{StudioFilters: []core.StringFilter{{Op: "=", Value: "éclair"}}}, 1},
		{"studio exact", core.Filter{StudioFilters: []core.StringFilter{{Op: "==", Value: "éclair studio"}}}, 1},
		{"include collection", core.Filter{IncludeCollectionNames: []string{"éclair saga"}}, 1},
		{"exclude collection", core.Filter{ExcludeCollectionNames: []string{"éclair saga"}}, 0},
	} {
		tc.filter.Type = core.TypeMovie
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: tc.filter, Limit: 1})
		if err != nil || page.Total != tc.total {
			t.Errorf("%s: total=%d, want %d, err=%v", tc.name, page.Total, tc.total, err)
		}
	}
}

func TestUnicodeFoldMigrationAndRollbackSafety(t *testing.T) {
	ctx := t.Context()
	dbDir := t.TempDir()
	dbPath := filepath.Join(dbDir, "ether.db")
	db, err := store.Open(ctx, dbDir)
	if err != nil {
		t.Fatal(err)
	}
	if store.DialectOf(db) != store.SQLite {
		db.Close()
		t.Skip("SQLite-only shadow fold columns and rollback safety test")
	}
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}

	// Seed an ASCII title and a Unicode title populating all 7 shadow-folded tables.
	if err := c.UpsertTitle(ctx, core.Title{
		Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Plain Movie", OriginalTitle: "Plain Original",
		Released:  time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		Genres:    []string{"Drama"},
		Keywords:  []string{"classic"},
		Studios:   []string{"Acme Studio"},
		Countries: []string{"Canada"},
		Cast:      []core.Person{{TMDB: 101, Name: "John Doe"}},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertTitle(ctx, core.Title{
		Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Éclair", OriginalTitle: "L'Éclair",
		Released:  time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		Genres:    []string{"Comédie"},
		Keywords:  []string{"Équipe"},
		Studios:   []string{"Éditions Lumière"},
		Countries: []string{"Österreich"},
		Cast:      []core.Person{{TMDB: 202, Name: "Renée Zellweger"}},
	}, true); err != nil {
		t.Fatal(err)
	}

	// Simulate an upgraded v0.3.33 DB where pre-existing rows have NULL *_fold
	// columns before the fold migration runs.
	for _, spec := range sqliteUnicodeFoldColumns {
		if _, err := db.ExecContext(ctx, `UPDATE `+spec.table+` SET `+spec.foldCol+`=NULL`); err != nil {
			t.Fatalf("clear %s.%s: %v", spec.table, spec.foldCol, err)
		}
	}

	// Pre-backfill queries must still match Unicode rows and not drop ASCII rows on negation.
	if page, err := c.Browse(ctx, core.BrowseQuery{
		Filter: core.Filter{Type: core.TypeMovie, TitleFilters: []core.StringFilter{{Op: "==", Value: "éclair"}}},
		Limit:  10,
	}); err != nil || page.Total != 1 {
		t.Fatalf("pre-backfill unicode title match: total=%d err=%v, want 1", page.Total, err)
	}
	if page, err := c.Browse(ctx, core.BrowseQuery{
		Filter: core.Filter{Type: core.TypeMovie, TitleFilters: []core.StringFilter{{Op: "!==", Value: "éclair"}}},
		Limit:  10,
	}); err != nil || page.Total != 1 || page.Items[0].Title != "Plain Movie" {
		t.Fatalf("pre-backfill negated unicode title match: total=%d items=%v err=%v", page.Total, page.Items, err)
	}

	// Run the one-time migration after simulating legacy rows.
	if _, err := db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE component='catalog_unicode_fold' AND version=3`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}

	// 1. Assert zero schema objects (tables, indexes, triggers, views) reference unicode_lower.
	rows, err := db.QueryContext(ctx, `SELECT type, name, sql FROM sqlite_master WHERE sql IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var typ, name, def string
		if err := rows.Scan(&typ, &name, &def); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		if strings.Contains(strings.ToLower(def), "unicode_lower") {
			rows.Close()
			t.Fatalf("schema object %s %q depends on app-defined unicode_lower: %s", typ, name, def)
		}
	}
	rows.Close()

	// 2. Verify ASCII rows kept NULL *_fold and Unicode rows were backfilled.
	for _, spec := range sqliteUnicodeFoldColumns {
		var nonNull, unfolded int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+spec.table+` WHERE `+spec.foldCol+` IS NOT NULL`).Scan(&nonNull); err != nil {
			t.Fatal(err)
		}
		if nonNull != 1 {
			t.Fatalf("%s.%s non-null count = %d, want 1 (only non-ASCII row)", spec.table, spec.foldCol, nonNull)
		}
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+spec.table+` WHERE `+spec.foldCol+` IS NULL AND `+spec.col+` GLOB '`+store.SQLiteNonASCIIGlob+`'`).Scan(&unfolded); err != nil {
			t.Fatal(err)
		}
		if unfolded != 0 {
			t.Fatalf("%s.%s unfolded count = %d, want 0", spec.table, spec.foldCol, unfolded)
		}
	}

	// 3. Verify EXPLAIN QUERY PLAN uses the plain partial *_fold and *_unfolded indexes in the actual exact-title and keyword lookups.
	explain := func(q string, args ...any) string {
		r, err := db.QueryContext(ctx, `EXPLAIN QUERY PLAN `+q, args...)
		if err != nil {
			t.Fatalf("explain %s: %v", q, err)
		}
		defer r.Close()
		var sb strings.Builder
		for r.Next() {
			var detail string
			if err := r.Scan(new(int), new(int), new(int), &detail); err != nil {
				t.Fatal(err)
			}
			sb.WriteString(detail + "\n")
		}
		return sb.String()
	}
	titleQuery, titleArgs := guideArtworkQuery(store.SQLite, core.TypeMovie, "éclair", 2020)
	if plan := explain(titleQuery, titleArgs...); !strings.Contains(plan, "catalog_titles_title_fold") || !strings.Contains(plan, "catalog_titles_title_unfolded") {
		t.Fatalf("title plan missing fold/unfolded indexes:\n%s", plan)
	}
	kwPred, kwArgs := store.FoldShadowEqSQL(store.SQLite, "keyword", "keyword_fold", "équipe")
	if plan := explain(`SELECT key FROM catalog_keywords WHERE `+kwPred, kwArgs...); !strings.Contains(plan, "catalog_keywords_keyword_fold") || !strings.Contains(plan, "catalog_keywords_keyword_unfolded") {
		t.Fatalf("keyword plan missing fold/unfolded indexes:\n%s", plan)
	}

	// Close the Ether DB cleanly before opening with plain sqlite3 CLI (no unicode_lower).
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// 4. Rollback / sqlite3 CLI proof: open without unicode_lower registered,
	// prove unicode_lower is absent, run PRAGMA integrity_check, and perform
	// INSERT, UPDATE (mutating previously folded rows without touching *_fold),
	// and DELETE on all 7 tables.
	sqlite3Bin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skipf("sqlite3 CLI not found on PATH: %v", err)
	}
	// The proof needs a stock CLI like the one an owner would use: FTS5 for
	// the search triggers and SQLite's own ASCII lower() for the existing
	// lower() indexes. Apple's system CLI has neither.
	if opts, err := exec.CommandContext(ctx, sqlite3Bin, ":memory:", "PRAGMA compile_options;").Output(); err != nil ||
		!strings.Contains(string(opts), "ENABLE_FTS5") || strings.Contains(string(opts), "ENABLE_ICU") {
		t.Skipf("sqlite3 CLI at %s lacks FTS5 or uses ICU lower(): %v", sqlite3Bin, err)
	}
	checkNoFunc := exec.CommandContext(ctx, sqlite3Bin, dbPath, `SELECT unicode_lower('É');`)
	if out, err := checkNoFunc.CombinedOutput(); err == nil || !strings.Contains(string(out), "no such function: unicode_lower") {
		t.Fatalf("expected sqlite3 CLI to lack unicode_lower; err=%v out=%q", err, string(out))
	}

	movie2Key := int64(core.MovieKey(2))
	rollbackSQL := fmt.Sprintf(`
.bail on
PRAGMA integrity_check;

-- 1. catalog_titles: INSERT, UPDATE existing folded row (v0.3.33 style without *_fold), DELETE
INSERT INTO catalog_titles(key, type, title, original_title, sort_title) VALUES (90001, 'movie', 'Café Temp', 'Le Café', 'cafe temp');
UPDATE catalog_titles SET title = 'Über', original_title = 'L''Über' WHERE key = %[1]d;
SELECT 'titles=' || changes();
DELETE FROM catalog_titles WHERE key = 90001;

-- 2. catalog_keywords
INSERT INTO catalog_keywords(key, keyword) VALUES (%[1]d, 'TempÉ');
UPDATE catalog_keywords SET keyword = 'Étoile' WHERE key = %[1]d AND keyword = 'Équipe';
SELECT 'keywords=' || changes();
DELETE FROM catalog_keywords WHERE key = %[1]d AND keyword = 'TempÉ';

-- 3. catalog_genres
INSERT INTO catalog_genres(key, genre) VALUES (%[1]d, 'TempÉ');
UPDATE catalog_genres SET genre = 'Fantôme' WHERE key = %[1]d AND genre = 'Comédie';
SELECT 'genres=' || changes();
DELETE FROM catalog_genres WHERE key = %[1]d AND genre = 'TempÉ';

-- 4. catalog_studios (also fires catalog_studio_names triggers)
INSERT INTO catalog_studios(key, studio) VALUES (%[1]d, 'Temp Studio É');
UPDATE catalog_studios SET studio = 'Studio Étoile' WHERE key = %[1]d AND studio = 'Éditions Lumière';
SELECT 'studios=' || changes();
DELETE FROM catalog_studios WHERE key = %[1]d AND studio = 'Temp Studio É';

-- 5. catalog_countries
INSERT INTO catalog_countries(key, country) VALUES (%[1]d, 'TempÉ');
UPDATE catalog_countries SET country = 'Suède' WHERE key = %[1]d AND country = 'Österreich';
SELECT 'countries=' || changes();
DELETE FROM catalog_countries WHERE key = %[1]d AND country = 'TempÉ';

-- 6. catalog_person_names
INSERT INTO catalog_person_names(person_tmdb, name) VALUES (90002, 'Temp Person É');
UPDATE catalog_person_names SET name = 'Zoë Kravitz' WHERE person_tmdb = 202;
SELECT 'people=' || changes();
DELETE FROM catalog_person_names WHERE person_tmdb = 90002;

-- 7. catalog_studio_names
INSERT INTO catalog_studio_names(studio, titles) VALUES ('Direct CLI Studio É', 1);
UPDATE catalog_studio_names SET titles = 2 WHERE studio = 'Direct CLI Studio É';
SELECT 'studio_names=' || changes();
DELETE FROM catalog_studio_names WHERE studio = 'Direct CLI Studio É';

PRAGMA integrity_check;
`, movie2Key)
	cmd := exec.CommandContext(ctx, sqlite3Bin, dbPath)
	cmd.Stdin = strings.NewReader(rollbackSQL)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("plain sqlite3 CLI writes failed after upgrade:\n%s\nerr=%v", string(out), err)
	}
	wantOut := "ok\ntitles=1\nkeywords=1\ngenres=1\nstudios=1\ncountries=1\npeople=1\nstudio_names=1\nok"
	if strings.TrimSpace(string(out)) != wantOut {
		t.Fatalf("sqlite3 CLI output = %q, want %q", strings.TrimSpace(string(out)), wantOut)
	}

	// 5. Re-open with Ether after the rollback session. Invalidation
	// triggers must have cleared stale folds so old values
	// do not match and newly mutated unfolded values match via *_unfolded indexes.
	db2, err := store.Open(ctx, dbDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	c2, err := New(db2, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		filter core.Filter
		want   int
	}{
		{"stale title cleared", core.Filter{Type: core.TypeMovie, TitleFilters: []core.StringFilter{{Op: "==", Value: "éclair"}}}, 0},
		{"new unfolded title matches", core.Filter{Type: core.TypeMovie, TitleFilters: []core.StringFilter{{Op: "==", Value: "über"}}}, 1},
		{"stale keyword cleared", core.Filter{Type: core.TypeMovie, Keywords: []string{"équipe"}}, 0},
		{"new unfolded keyword matches", core.Filter{Type: core.TypeMovie, Keywords: []string{"étoile"}}, 1},
		{"stale genre cleared (exclude old leaves both)", core.Filter{Type: core.TypeMovie, ExcludeGenres: []string{"comédie"}}, 2},
		{"new unfolded genre excluded", core.Filter{Type: core.TypeMovie, ExcludeGenres: []string{"fantôme"}}, 1},
		{"stale studio cleared", core.Filter{Type: core.TypeMovie, StudioFilters: []core.StringFilter{{Op: "==", Value: "éditions lumière"}}}, 0},
		{"new unfolded studio matches", core.Filter{Type: core.TypeMovie, StudioFilters: []core.StringFilter{{Op: "==", Value: "studio étoile"}}}, 1},
	} {
		page, err := c2.Browse(ctx, core.BrowseQuery{Filter: tc.filter, Limit: 5})
		if err != nil || page.Total != tc.want {
			t.Errorf("post-rollback pre-drain %s: total=%d want %d err=%v", tc.name, page.Total, tc.want, err)
		}
	}
	for _, ctc := range []struct {
		needle string
		want   int
	}{
		{"österreich", 0},
		{"suède", 1},
	} {
		cpred, cargs := store.FoldShadowEqSQL(store.SQLite, "country", "country_fold", ctc.needle)
		var cnt int
		if err := db2.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_countries WHERE `+cpred, cargs...).Scan(&cnt); err != nil || cnt != ctc.want {
			t.Fatalf("post-rollback country(%q) = %d, want %d, err=%v", ctc.needle, cnt, ctc.want, err)
		}
	}
	sq, sargs := c2.studioNamesLike("%studio étoile%", "studio étoile")
	var studioName string
	if err := db2.QueryRowContext(ctx, sq, sargs...).Scan(&studioName); err != nil || studioName != "Studio Étoile" {
		t.Fatalf("post-rollback studioNamesLike = %q, err=%v", studioName, err)
	}
	people, err := c2.MatchPeople(ctx, []string{"zoë"}, 5)
	if err != nil || len(people) != 1 || people[0].TMDB != 202 {
		t.Fatalf("post-rollback MatchPeople(zoë) = %+v, err=%v", people, err)
	}
	if oldPeople, err := c2.MatchPeople(ctx, []string{"renée"}, 5); err != nil || len(oldPeople) != 0 {
		t.Fatalf("post-rollback stale MatchPeople(renée) = %+v, err=%v", oldPeople, err)
	}

}

// TagNames is what MediaBrowser clients send as Tags: a title matches when any
// name is one of its provider keywords or owner tags.
func TestBrowseTagNamesMatchKeywordOrOwnerTag(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, title := range []core.Title{
		{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Keyworded", Released: released, Keywords: []string{"action comedy"}},
		{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Owner tagged", Released: released},
		{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "Neither", Released: released, Keywords: []string{"heist"}},
	} {
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'favourites')`, int64(core.MovieKey(2))); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		names []string
		total int
	}{
		{"keyword", []string{"Action Comedy"}, 1},
		{"owner tag", []string{"favourites"}, 1},
		{"either", []string{"action comedy", "favourites"}, 2},
		{"unknown", []string{"zzzz-nothing"}, 0},
	} {
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, TagNames: tc.names}, Limit: 5})
		if err != nil || page.Total != tc.total {
			t.Errorf("%s: total=%d, want %d, err=%v", tc.name, page.Total, tc.total, err)
		}
	}
}
