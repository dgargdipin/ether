package catalog

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestColdSectionListingPlans(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite section indexes")
	}
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	t.Run("updated seasons stop at the page boundary", func(t *testing.T) {
		ctx, stats := store.WithQueryStats(t.Context())
		_, err := c.BrowseStoredSeasons(ctx, core.BrowseQuery{
			Filter: core.Filter{Type: core.TypeSeason, ManualLibraryID: 1},
			Sort:   core.SortUpdated, Desc: true, Limit: 100, NoTotal: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range stats.Statements() {
			if !strings.Contains(stmt.SQL, "ORDER BY s.fetched_at DESC") {
				continue
			}
			rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+stmt.SQL, make([]any, strings.Count(stmt.SQL, "?"))...)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			ordered := false
			for rows.Next() {
				var id, parent, unused int
				var step string
				if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
					t.Fatal(err)
				}
				ordered = ordered || strings.Contains(step, "catalog_plex_cover_fetched_at_asc")
				if strings.Contains(step, "TEMP B-TREE FOR ORDER BY") {
					t.Fatalf("season page sorts its candidates: %s", step)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if !ordered {
				t.Fatal("season page did not walk the update index")
			}
			return
		}
		t.Fatal("missing updated season page")
	})
	t.Run("manual exclusions in a bounded movie count", func(t *testing.T) {
		ctx, stats := store.WithQueryStats(core.WithClientCatalogueCount(t.Context()))
		for i, manual := range []string{"", "movie", "movie"} {
			_, err := db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable,detail,manual_type,manual_library)
				VALUES(?,'movie','Example','example',1,1,1,?,?)`, i+1, manual, i)
			if err != nil {
				t.Fatal(err)
			}
		}
		f := core.Filter{Type: core.TypeMovie, ManualLibraryID: 1, IncludeKeys: []core.RatingKey{1, 2, 3}}
		where, args, err := c.browseWhere(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		total, exact, err := c.countBrowseCheap(ctx, f, "", where, args, false, false)
		if err != nil || !exact || total != 2 {
			t.Fatalf("want ordinary movie and matching manual movie, got %d exact=%v err=%v", total, exact, err)
		}
		for _, stmt := range stats.Statements() {
			if strings.Contains(stmt.SQL, "INDEXED BY catalog_manual_titles ") {
				return
			}
		}
		t.Fatal("missing sparse manual title lookup")
	})
}
