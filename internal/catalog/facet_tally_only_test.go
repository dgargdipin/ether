package catalog

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A tally-only facet read answers from the tally or not at all: it never
// starts a count, and it answers nothing once recent writes leave more to
// correct than its budget. Indexed reads keep their behaviour.
func TestTallyOnlyFacetReads(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	c.SetNow(func() time.Time { return time.Unix(1770000000, 0) })
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable)
		VALUES(?,'movie','Alpha','alpha',1600000000,1)`, core.MovieKey(1)); err != nil {
		t.Fatal(err)
	}
	tallyOnly := core.WithTallyOnlyFacetReads(ctx)
	plain := core.Filter{Type: core.TypeMovie}
	if vals, err := c.FacetFilter(tallyOnly, plain, "firstCharacter"); err != nil || len(vals) != 1 || vals[0].Key != "A" || vals[0].Count != 1 {
		t.Fatalf("plain tally-only read: %+v, %v", vals, err)
	}

	// The tally does not keep the home-release window, so this filter
	// would otherwise be counted in the background.
	gated := core.Filter{Type: core.TypeMovie, DigitalDiscovery: true}
	if vals, err := c.FacetFilter(tallyOnly, gated, "firstCharacter"); err != nil || len(vals) != 0 {
		t.Fatalf("untallied tally-only read: %+v, %v", vals, err)
	}
	c.hydrateMu.Lock()
	started := len(c.hydrating)
	c.hydrateMu.Unlock()
	if started != 0 {
		t.Fatalf("tally-only read started %d counts", started)
	}

	// Titles released after the cutoff are re-checked on every read.
	if _, err := c.db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable)
		SELECT CAST(? AS BIGINT)+i,'movie','Beta','beta',1800000000,1 FROM n`, tallyOnlyBudget+2, int64(core.MovieKey(0))); err != nil {
		t.Fatal(err)
	}
	c.writeGen.Add(1)
	if vals, err := c.FacetFilter(tallyOnly, plain, "firstCharacter"); err != nil || len(vals) != 0 {
		t.Fatalf("tally-only read over budget: %+v, %v", vals, err)
	}
	vals, err := c.FacetFilter(core.WithIndexedFacetReads(ctx), plain, "firstCharacter")
	if err != nil || len(vals) == 0 {
		t.Fatalf("indexed read over the tally-only budget: %+v, %v", vals, err)
	}
}
