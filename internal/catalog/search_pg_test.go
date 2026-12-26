package catalog

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/namematch"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresTitlePickerReusesBoundedPostingRead(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL picker postings")
	}
	ctx := t.Context()
	c.RunPostgresStoredLexicon(ctx)
	if ready, err := c.StoredSearchReady(ctx); err != nil || !ready || !c.storedRankReady(ctx) {
		t.Fatal("stored posting ranks are pending")
	}

	// Both names contribute to the same range. It must retain one ranked
	// result per title when read whole and when walked in tier order.
	var titles []core.Title
	for i := range storedPostingCompleteRead + 1 {
		titles = append(titles, core.Title{
			Key:           core.MovieKey(int64(i + 1)),
			Type:          core.TypeMovie,
			Title:         fmt.Sprintf("Starlight %d", i),
			OriginalTitle: fmt.Sprintf("Starshine %d", i),
		})
	}
	arms := []storedPostingArm{{
		gram: "n:star", gramEnd: "n:stas", gramStrict: true,
		kinds: "'movie'", tier: postingNameStart,
	}}
	const window = 8
	check := func(t *testing.T, count int) {
		t.Helper()
		original := c.renderStoredPostingRanks(ctx, arms, "", nil, window, false)
		picker := c.renderPostingRanks(ctx, arms, "", nil, window, false, true)
		if strings.Count(picker.sql, "picker_postings AS MATERIALIZED") != 1 ||
			strings.Contains(picker.sql, "posting_hits") {
			t.Fatalf("picker did not reuse the rows from its bounded probe: %s", picker.sql)
		}
		want, err := c.readLexemeRankSource(ctx, original.groupTitles(), UnmatchedTitleName, window)
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.readLexemeRankSource(ctx, picker.groupTitles(), UnmatchedTitleName, window)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != count || !slices.Equal(got, want) {
			t.Fatalf("picker ranks = %+v, want %d hits matching %+v", got, count, want)
		}
	}

	if err := c.upsertMany(ctx, titles[:2], upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	t.Run("complete range", func(t *testing.T) { check(t, 2) })

	if err := c.upsertMany(ctx, titles[2:], upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	t.Run("long range", func(t *testing.T) { check(t, window) })
}

func TestTitleMatchPostgresUsesUnionForTrigrams(t *testing.T) {
	cond, args := titleMatchForDialect(store.Postgres, "", "gilded", true)
	if strings.Contains(cond, "EXISTS") {
		t.Fatalf("postgres >=3 rune titleMatch fell back to OR EXISTS: %s", cond)
	}
	if !strings.Contains(cond, "UNION") || !strings.Contains(cond, "ILIKE") {
		t.Fatalf("postgres >=3 rune titleMatch should use UNION + ILIKE: %s", cond)
	}
	if len(args) != 3 {
		t.Fatalf("got %d args, want 3", len(args))
	}

	shortCond, shortArgs := titleMatchForDialect(store.Postgres, "t.", "up", true)
	if !strings.Contains(shortCond, "EXISTS") || len(shortArgs) != 3 {
		t.Fatalf("postgres <3 rune titleMatch should keep EXISTS fallback: %s (%v)", shortCond, shortArgs)
	}
}

func TestSearchLiteralPostgresQueryAndWalkCount(t *testing.T) {
	q, args := searchLiteralPostgresQuery("gilded", "'season','episode'", "adult=0 AND ", "popularity", " AND 1=?", []any{1}, 2022, 5, false, true)
	if strings.Count(q, "UNION") != 1 || strings.Count(q, "EXISTS") != 2 || strings.Count(q, searchWithoutAlias("catalog_titles.key")) != 2 || !strings.Contains(q, "ILIKE") {
		t.Fatalf("unexpected postgres searchLiteral SQL: %s", q)
	}
	if strings.Count(q, "?") != len(args) {
		t.Fatalf("placeholder count %d != args %d", strings.Count(q, "?"), len(args))
	}

	qNoGate, argsNoGate := searchLiteralPostgresQuery("gilded", "'season','episode'", "", "popularity", "", nil, 0, 5, false, true)
	if strings.Count(qNoGate, "?") != len(argsNoGate) {
		t.Fatalf("no-gate placeholder count %d != args %d", strings.Count(qNoGate, "?"), len(argsNoGate))
	}

	cq, cargs := searchWalkCountQuery(store.Postgres, " AND adult=0", "", "love", nil, searchDenseMatches, true)
	if strings.Count(cq, "UNION") != 1 || strings.Count(cq, "EXISTS") != 2 || strings.Count(cq, searchWithoutAlias("catalog_titles.key")) != 2 || !strings.Contains(cq, "ILIKE") {
		t.Fatalf("unexpected postgres searchWalkCount SQL: %s", cq)
	}
	if strings.Count(cq, "?") != len(cargs) {
		t.Fatalf("count placeholder count %d != args %d", strings.Count(cq, "?"), len(cargs))
	}
}

func TestPostgresUnicodeTitlePeopleAndFranchiseSearch(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL Unicode search indexes")
	}
	ctx := t.Context()
	for _, stmt := range []string{
		`INSERT INTO catalog_titles(key,type,title,original_title,collection_id,collection_name,browsable) VALUES
		 (1,'movie','ÉTÉ','',14,'ΣΕΙΡΑ',1), (2,'movie','Second','НОВОСТИ',14,'ΣΕΙΡΑ',1),
		 (3,'movie','Third','',15,'',1), (4,'movie','Fourth','',15,'',1)`,
		`INSERT INTO catalog_alt_titles(key,title) VALUES (3,'ΕΛΛΑΔΑ')`,
		`INSERT INTO catalog_credits(key,person_tmdb,name) VALUES (1,10,'АННА ОРЛОВА')`,
		`INSERT INTO catalog_collections(tmdb_id,name) VALUES (15,'КОЛЛЕКЦИЯ')`,
		`UPDATE catalog_franchises SET name='' WHERE collection_id=15`, // Exercise the metadata fallback.
	} {
		if _, err := c.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if !c.pgSearchReady.Load() {
		ready, err := c.ensurePostgresSearchIndexes(ctx)
		if err != nil || !ready {
			t.Fatalf("build Unicode search indexes: ready=%v err=%v", ready, err)
		}
		c.pgSearchReady.Store(true)
	}
	for query, want := range map[string]int64{"été": 1, "новости": 2, "ελλαδα": 3, "É": 1, "Second": 2} {
		predicate, args := c.titleMatch("t.", query)
		var got int64
		err := c.db.QueryRowContext(ctx, `SELECT t.key FROM catalog_titles t WHERE `+predicate, args...).Scan(&got)
		if err != nil || got != want {
			t.Fatalf("title match %q = %d, %v, want %d", query, got, err, want)
		}
	}
	people, _, err := c.libraryFacetPeopleSearch(ctx, "cast", "рлов", namematch.Parse("рлов"), false, 0, 10, "t.type='movie'", nil)
	if err != nil || len(people) != 1 || people[0].Name != "АННА ОРЛОВА" {
		t.Fatalf("people infix = %+v, %v", people, err)
	}
	for query, want := range map[string]int64{"σειρα": 14, "оллек": 15} {
		got, err := c.FranchisesSearch(ctx, query, 0, 0, 10)
		if err != nil || len(got) != 1 || got[0].Key.TMDB() != want {
			t.Fatalf("franchise match %q = %+v, %v, want %d", query, got, err, want)
		}
	}
}

func TestPostgresShortPeoplePrefixAndPaging(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL people search")
	}
	ctx := t.Context()
	for _, stmt := range []string{
		`INSERT INTO catalog_titles(key,type,title,browsable) VALUES
		 (1,'movie','First',1), (2,'movie','Second',1), (3,'show','Hidden',1)`,
		`INSERT INTO catalog_credits(key,person_tmdb,name,kind) VALUES
		 (1,10,'A Vekler','cast'), (1,11,'B Vek Kravitz','cast'), (2,11,'B Vek Kravitz','cast'),
		 (1,12,'C Cavek','cast'), (3,13,'0 Vek Hidden','cast'), (1,14,'0 Vek Director','director'),
		 (1,15,'D Evék','cast'), (1,16,'E Calv Ekland','cast'), (1,17,'F Mazöe','cast')`,
		`INSERT INTO catalog_credits(key,person_tmdb,name,kind,role) VALUES (1,10,'A Vekler','cast','Second role')`,
	} {
		if _, err := c.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		query     string
		byCount   bool
		offset    int
		person    int64
		itemCount int
		more      bool
	}{
		{"vek", false, 0, 10, 1, true},
		{"vek", false, 1, 11, 2, true},
		{"vek", false, 2, 12, 1, true},
		{"vek", false, 3, 15, 1, false},
		{"vek", true, 0, 11, 2, true},
		{"vek", true, 1, 10, 1, true},
		{"vek ravitz", false, 0, 11, 2, false},
		{"Zoë", false, 0, 17, 1, false},
		{"Zoë", true, 0, 17, 1, false},
	} {
		people, more, err := c.libraryFacetPeopleSearch(ctx, "cast", tt.query, namematch.Parse(tt.query), tt.byCount,
			tt.offset, 1, "t.type=?", []any{"movie"})
		if err != nil || len(people) != 1 || people[0].PersonTMDB != tt.person || people[0].ItemCount != tt.itemCount || more != tt.more {
			t.Fatalf("%q count order %v offset %d = %+v, more=%v, err=%v", tt.query, tt.byCount, tt.offset, people, more, err)
		}
	}
	if c.pgSearchReady.Load() {
		short, _ := c.personPrefixSQL(namematch.Parse("vek"), 20)
		long, _ := c.personPrefixSQL(namematch.Parse("vek kravitz"), 20)
		if strings.Contains(short, "ether_search_key") || !strings.Contains(long, "ether_search_key") {
			t.Fatalf("unexpected short token or multi-word routing\nshort: %s\nmulti-word: %s", short, long)
		}
	}
}

func TestPostgresSingleTokenPeoplePrefixUsesLexemeIndex(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL person prefix index")
	}
	ctx := t.Context()
	for _, stmt := range []string{
		// "Sta Ar" contains all the hex trigrams of "star" across its
		// indexed tokens, but no token starts with "star".
		`INSERT INTO catalog_person_names (person_tmdb, name, credits)
		 SELECT n, 'Sta Ar ' || n, 100 FROM generate_series(100, 8291) n`,
		`INSERT INTO catalog_person_names (person_tmdb, name, credits) VALUES
		 (1,'Star',1), (2,'A Star',2), (3,'Star Jones',5), (4,'A Stárling',30),
		 (5,'Starlake B',30), (6,'S Tar',7), (7,'Star Hidden',0), (8,'Northstar Field',40)`,
		`VACUUM (ANALYZE) catalog_person_names`,
	} {
		if _, err := c.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	// Exercise routing with the optional trigram search path available.
	c.pgSearchReady.Store(true)
	query, args := c.personPrefixSQL(namematch.Parse("star"), peopleSearchCandidateCap)
	if strings.Contains(query, "ether_search_key") {
		t.Fatalf("single-token prefix still probes hex trigrams: %s", query)
	}
	var plan string
	if err := c.db.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+query, args...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, `"Index Name": "catalog_person_names_search_tokens"`) {
		t.Fatalf("person prefix did not use the lexeme index: %s", plan)
	}

	got, err := c.MatchPeople(ctx, []string{"STAR"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, match := range got {
		ids = append(ids, match.TMDB)
	}
	if want := []int64{6, 1, 3, 2, 4, 5}; !slices.Equal(ids, want) {
		t.Fatalf("ranked matches = %v, want %v", ids, want)
	}
}
