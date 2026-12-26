package catalog

import (
	"database/sql/driver"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestJumpTallySQLiteReleaseCorrections(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1770000000, 0)
	c.SetNow(func() time.Time { return now })
	released := now.Add(-48 * time.Hour).Unix()
	future := now.Add(24 * time.Hour).Unix()
	movie := core.MovieKey(0)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE catalog_tally_horizon SET ts=? WHERE id=1`, now.Unix())
	exec(`WITH RECURSIVE ids(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM ids WHERE i<202)
	 INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable)
	 SELECT ?+i,'movie',CASE WHEN i=1 THEN 'Alpha' ELSE 'Beta' END,
	 CASE WHEN i=1 THEN 'alpha' ELSE 'beta' END,?,1 FROM ids`, movie, released)
	if _, err := c.foldLibraryTallies(ctx); err != nil {
		t.Fatal(err)
	}

	f := core.Filter{Type: core.TypeMovie}
	shape, ok := c.jumpShape(f)
	if !ok || !shape.staged {
		t.Fatal("need the staged jump tally")
	}
	inputs, args, ok := c.jumpCorrectionInputs(ctx, shape, f)
	if !ok {
		t.Fatal("jump correction inputs exceeded the budget")
	}
	where, whereArgs, err := c.browseWhere(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	tally, tallyArgs := c.jumpTallyCTEs(shape, where, whereArgs)
	args = append(args, tallyArgs...)
	for i, arg := range args {
		args[i], err = driver.DefaultParameterConverter.ConvertValue(arg)
		if err != nil {
			t.Fatal(err)
		}
	}
	plan, err := store.OpenSQLitePlanReader(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	measure := func() int64 {
		t.Helper()
		steps, err := store.SQLiteStatementSteps(ctx, plan, `WITH `+inputs+`, `+tally+`
		 SELECT exact,value,n FROM jump_exact LEFT JOIN jump_counts ON TRUE ORDER BY value`, args)
		if err != nil {
			t.Fatal(err)
		}
		return steps
	}
	assertCounts := func(beta int) {
		t.Helper()
		want := []core.FacetValue{{Key: "A", Count: 1}, {Key: "B", Count: beta}}
		got, exact, err := c.jumpTally(ctx, f)
		if err != nil || !exact || !reflect.DeepEqual(got, want) {
			t.Fatalf("jump counts = %v, exact %v, err %v; want %v", got, exact, err, want)
		}
	}

	// Moving a settled movie into the future leaves a negative first-letter
	// delta until the background fold catches up. The future movies add no rechecks.
	exec(`UPDATE catalog_titles SET released_ts=? WHERE key BETWEEN ? AND ?`, future, movie+3, movie+22)
	assertCounts(181)
	small := measure()
	exec(`UPDATE catalog_titles SET released_ts=? WHERE key BETWEEN ? AND ?`, future, movie+23, movie+202)
	assertCounts(1)
	if large := measure(); large > small {
		t.Fatalf("SQLite jump tally steps grew from %d to %d with 180 more pending deltas", small, large)
	}
	anchor := f
	anchor.NameStartsWithOrGreater = "b"
	page, err := c.browseJumpPage(ctx, core.BrowseQuery{Filter: anchor, Sort: core.SortTitle, Limit: 1})
	if err != nil || !page.TotalExact || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Key != movie+2 {
		t.Fatalf("B anchor after the release corrections = %+v, %v", page, err)
	}

	// Count all raw deltas toward the same limit, even if they cancel out.
	exec(`WITH RECURSIVE ids(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM ids WHERE i<?)
	 INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d)
	 SELECT 'movie','first','B',0,CASE WHEN i%2=0 THEN 1 ELSE -1 END FROM ids`, tallyOnlyBudget-200)
	assertCounts(1)
	exec(`INSERT INTO catalog_facet_tally_delta(type,facet,value,rating_rank,d) VALUES('movie','first','B',0,0)`)
	if got, exact, err := c.jumpTally(ctx, f); err != nil || exact || len(got) != 0 {
		t.Fatalf("jump tally over the delta budget = %v, exact %v, err %v", got, exact, err)
	}
	if _, err := c.foldLibraryTallies(ctx); err != nil {
		t.Fatal(err)
	}
	assertCounts(1)
	c.SetNow(func() time.Time { return time.Unix(future, 0) })
	assertCounts(201)
}
