package catalog

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSectionBrowseSortQueryPlan(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite query plan")
	}
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, alias, index string
		typ                core.MediaType
		terms              []core.BrowseSortTerm
	}{
		{"latest air date", "s", "catalog_season_added_asc", core.TypeSeason, []core.BrowseSortTerm{{Sort: core.SortAdded, Desc: true}}},
		{"premiere", "s", "catalog_season_premiere_asc", core.TypeSeason, []core.BrowseSortTerm{{Sort: core.SortReleased, MissingLast: true}}},
		{"show title", "e", "catalog_episode_show_title_asc", core.TypeEpisode, []core.BrowseSortTerm{{Sort: core.SortTitle, Scope: core.TypeShow}}},
		{"title and episode number", "e", "catalog_plex_cover_sort_title_asc", core.TypeEpisode, []core.BrowseSortTerm{{Sort: core.SortTitle}, {Sort: core.SortIndex}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stats := store.WithQueryStats(t.Context())
			q := core.BrowseQuery{Filter: core.Filter{Type: tc.typ}, SortTerms: tc.terms}
			var predicate string
			var args []any
			var err error
			if tc.typ == core.TypeSeason {
				predicate, args, err = c.storedSeasonsWhere(ctx, q.Filter, false)
			} else {
				predicate, args, err = c.storedEpisodesWhere(ctx, q.Filter)
			}
			if err != nil {
				t.Fatal(err)
			}
			from := c.sortPageFrom(tc.alias, "")
			if _, err := c.browseSortTermPage(ctx, q, tc.alias, from, predicate, args, 0, 10); err != nil {
				t.Fatal(err)
			}
			for _, stmt := range stats.Statements() {
				if !strings.HasPrefix(stmt.SQL, "SELECT "+tc.alias+".key,") {
					continue
				}
				rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+stmt.SQL, append(args, 10, 0)...)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var plan strings.Builder
				for rows.Next() {
					var id, parent, unused int
					var step string
					if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
						t.Fatal(err)
					}
					plan.WriteString(step + "\n")
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				// Rows that tie are sorted among themselves; the page never is.
				if !strings.Contains(plan.String(), tc.index) || strings.Contains(plan.String(), "TEMP B-TREE FOR ORDER BY") {
					t.Fatalf("expected ordered walk of %s:\n%s", tc.index, &plan)
				}
				return
			}
			t.Fatal("missing section browse page SQL")
		})
	}
}

func TestSectionBrowseYearHistoryOrder(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// More than the previous cap, with ties on year, last viewed and title.
	if _, err := db.ExecContext(ctx, `
WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<720)
INSERT INTO catalog_titles(key,type,title,sort_title,year,released_ts,browsable)
SELECT 1000000000000000+CAST(n AS BIGINT),'movie','Movie','movie-'||(n%7),2020+n%4,1500000000,1 FROM seq`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO state_watch(user_id,rating_key,last_viewed_at)
SELECT 1,key,100+key%3 FROM catalog_titles WHERE key%5<2`); err != nil {
		t.Fatal(err)
	}
	q := core.BrowseQuery{
		Filter:       core.Filter{Type: core.TypeMovie},
		SortViewerID: 1,
		SortTerms: []core.BrowseSortTerm{
			{Sort: core.SortYear, Desc: true},
			{Sort: core.SortLastViewed, Desc: true, MissingLast: true},
			{Sort: core.SortTitle},
		},
	}
	const where = "t.type=? AND t.adult=0 AND t.browsable=1"
	args := []any{"movie"}
	want, err := c.readBrowseSortTerms(ctx, q, "t", "catalog_titles t", where, args, 0, 720)
	if err != nil || len(want) != 720 {
		t.Fatalf("reference page has %d items, want 720: %v", len(want), err)
	}
	for _, offset := range []int{0, 70, 160, 179, 180, 360, 699, 720} {
		request, stats := store.WithQueryStats(ctx)
		got, err := c.browseSortTermPage(request, q, "t", "catalog_titles t", where, args, offset, 37)
		expected := want[offset:min(offset+37, len(want))]
		if err != nil || len(got) != len(expected) {
			t.Fatalf("offset %d returned %d items, want %d: %v", offset, len(got), len(expected), err)
		}
		for i := range got {
			if got[i].Key != expected[i].Key || got[i].LastViewedSortAt != expected[i].LastViewedSortAt {
				t.Fatalf("offset %d item %d: got %d at %d, want %d at %d", offset, i,
					got[i].Key, got[i].LastViewedSortAt, expected[i].Key, expected[i].LastViewedSortAt)
			}
		}
		if offset == 0 && store.DialectOf(db) == store.SQLite {
			var indexedYear, indexedHistory bool
			for _, stmt := range stats.Statements() {
				indexedYear = indexedYear || strings.Contains(stmt.SQL, "INDEXED BY catalog_plex_cover_year_asc")
				indexedHistory = indexedHistory || strings.Contains(stmt.SQL, "INDEXED BY state_watch_last_viewed")
			}
			if !indexedYear || !indexedHistory {
				t.Fatal("year/history browse did not drive from both indexes")
			}
		}
	}
}
