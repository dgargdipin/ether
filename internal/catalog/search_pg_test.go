package catalog

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/namematch"
	"github.com/braedonsaunders/ether/internal/store"
)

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
	if strings.Count(q, "UNION") != 1 || strings.Contains(q, "EXISTS") || !strings.Contains(q, "ILIKE") {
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
	if strings.Count(cq, "UNION") != 1 || strings.Contains(cq, "EXISTS") || !strings.Contains(cq, "ILIKE") {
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
		long, _ := c.personPrefixSQL(namematch.Parse("kravitz"), 20)
		if strings.Contains(short, "ether_search_key") || !strings.Contains(long, "ether_search_key") {
			t.Fatalf("unexpected short/long token routing\nshort: %s\nlong: %s", short, long)
		}
	}
}
