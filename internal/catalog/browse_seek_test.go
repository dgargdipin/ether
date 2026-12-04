package catalog

import (
	"context"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A page that seeks past the previous page's last title is the page an
// offset reads, ties of the sort value included, for every seekable sort.
func TestSeekPageMatchesOffsetPage(t *testing.T) {
	c := largeCatalogue(t, 0)
	rng := rand.New(rand.NewPCG(3, 4))
	released := time.Now().Add(-48 * time.Hour).Unix()
	for i := 1; i <= 700; i++ {
		// Few distinct values per column, so page ends fall inside ties.
		title := []string{"alpha", "bravo", "charlie", "delta"}[rng.IntN(4)]
		if _, err := c.db.Exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,year,released_ts,popularity,rating,runtime_sec,browsable,adult) VALUES(?,?,?,?,?,?,?,?,?,?,1,0)`,
			int64(core.MovieKey(int64(i))), "movie", i, title, title, 1990+rng.IntN(5), released-int64(rng.IntN(6))*86400, float64(rng.IntN(7)), float64(rng.IntN(5)), 3600*rng.IntN(3)); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	keys := func(p core.Page) []core.RatingKey {
		out := make([]core.RatingKey, len(p.Items))
		for i, it := range p.Items {
			out[i] = it.Key
		}
		return out
	}
	for _, sort := range []core.SortOrder{core.SortTitle, core.SortPopularity, core.SortRating, core.SortYear, core.SortReleased, core.SortDuration, core.SortAdded} {
		for _, desc := range []bool{false, true} {
			q := core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: sort, Desc: desc, Limit: 50}
			var after core.RatingKey
			for offset := 0; offset < 760; offset += 50 {
				q.Offset, q.AfterKey = offset, 0
				want, err := c.Browse(ctx, q)
				if err != nil {
					t.Fatal(err)
				}
				if offset > 0 {
					q.Offset, q.AfterKey = 0, after
					got, err := c.Browse(ctx, q)
					if err != nil {
						t.Fatal(err)
					}
					if !slices.Equal(keys(got), keys(want)) || got.Total != want.Total {
						t.Fatalf("%s desc=%v offset %d: seek %v (total %d), offset %v (total %d)", sort, desc, offset, keys(got), got.Total, keys(want), want.Total)
					}
				}
				if len(want.Items) > 0 {
					after = want.Items[len(want.Items)-1].Key
				}
			}
		}
	}
}

// The watch-row count equals the count of the played predicate it replaces.
func TestCountWatchedMatchesStatePredicate(t *testing.T) {
	c := largeCatalogue(t, 300)
	for i := 1; i <= 300; i += 3 {
		views := i % 2
		if _, err := c.db.Exec(`INSERT INTO state_watch(user_id,rating_key,view_count) VALUES(7,?,?)`, int64(core.MovieKey(int64(i))), views); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	for _, f := range []core.Filter{{Type: core.TypeMovie}, {Type: core.TypeMovie, YearFrom: 2000, YearTo: 2000}, {Type: core.TypeMovie, ExcludeKeys: []core.RatingKey{core.MovieKey(1), core.MovieKey(7)}}} {
		got, err := c.CountWatched(ctx, f, 7)
		if err != nil {
			t.Fatal(err)
		}
		played := f
		played.Group = &core.FilterGroup{UserID: 7, Unwatched: new(bool)}
		want, err := c.Browse(ctx, core.BrowseQuery{Filter: played, Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		if got != want.Total || got == 0 {
			t.Fatalf("%+v: watch-row count %d, predicate count %d", f, got, want.Total)
		}
	}
}

func TestFilteredLetterCountMatchesIndexedTitleSeek(t *testing.T) {
	c := largeCatalogue(t, 0)
	ctx := context.Background()
	for n, title := range []string{"Alpha", "Beta", "Bravo", "Charlie"} {
		year := 2000
		if title == "Beta" {
			year = 1980
		}
		if err := c.UpsertTitle(ctx, core.Title{Key: core.MovieKey(int64(n + 1)), Type: core.TypeMovie,
			Title: title, Year: year, Released: time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC)}, true); err != nil {
			t.Fatal(err)
		}
	}
	filter := core.Filter{Type: core.TypeMovie, Group: &core.FilterGroup{Operator: "and", Children: []core.FilterGroup{
		{Filter: &core.Filter{YearFrom: 2000}},
	}}}
	for _, initial := range []string{"A", "B", "C"} {
		f := filter
		f.FirstCharacter = initial
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: f, Sort: core.SortTitle, Limit: 1, NoTotal: true, CheapTotal: true})
		if err != nil || !page.TotalExact || page.Total != 1 || len(page.Items) != 1 {
			t.Fatalf("%s letter count %+v %v", initial, page, err)
		}
	}
	filter.NameStartsWithOrGreater = "B"
	page, err := c.Browse(ctx, core.BrowseQuery{Filter: filter, Sort: core.SortTitle, Limit: 2, NoTotal: true})
	if err != nil || len(page.Items) != 2 || page.Items[0].Title != "Bravo" || page.Items[1].Title != "Charlie" {
		t.Fatalf("seek page %+v %v", page, err)
	}
}
