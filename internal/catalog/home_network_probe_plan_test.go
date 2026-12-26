package catalog

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSQLiteDraftNetworkKeywordProbeSeeks(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite-cached", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	c := &Catalog{db: db}
	p := networkReadPlan{
		dialect:   store.SQLite,
		indexedBy: c.indexedBy,
		scopes:    []string{"nonmanual"},
		lo:        0,
		hi:        5,
	}
	query, args := p.keywordCandidates("?", "harbor tv", libraryfilter.NetworkFacetSeek{
		Keywords: []string{"draft-keyword-miss"},
	})
	plan := explainPlanLines(t, ctx, c, query, args...)
	var seeks int
	for _, detail := range strings.Split(plan, " | ") {
		if strings.Contains(detail, "catalog_keywords_console_lower") {
			if !strings.HasPrefix(detail, "SEARCH k ") || !strings.Contains(detail, "(<expr>=?") {
				t.Fatalf("expected a keyword index seek, got %q\n%s", detail, plan)
			}
			seeks++
		}
	}
	// The raw word check, bucket sample, point lookup and keyword-driven path.
	if seeks != 4 {
		t.Fatalf("got %d keyword index seeks, want 4:\n%s", seeks, plan)
	}
}
