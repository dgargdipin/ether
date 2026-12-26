package catalog

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Jellyfin/Emby "Parental rating" orders by the content-rating rank, and a
// studio list matches any selected studio (StudioIds or Studios with two studios).
func TestBrowseContentRatingSortAndAnyStudio(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	for i, x := range []struct {
		rating, studio string
	}{{"R", "Northlight"}, {"G", "Sunbeam"}, {"PG-13", "Northlight"}, {"PG", "Harbor"}, {"", "Northlight"}} {
		ti := core.Title{
			Key: core.MovieKey(int64(8100 + i)), Type: core.TypeMovie, IDs: core.IDs{TMDB: int64(8100 + i)},
			Title: x.rating + " movie", SortTitle: x.rating + " movie", ContentRating: x.rating,
			Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), Studios: []string{x.studio}, Popularity: float64(10 - i),
		}
		if err := c.UpsertTitle(ctx, ti, true); err != nil {
			t.Fatal(err)
		}
	}
	ratings := func(q core.BrowseQuery) []string {
		t.Helper()
		page, err := c.Browse(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, x := range page.Items {
			out = append(out, x.ContentRating)
		}
		return out
	}
	if got := ratings(core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortContentRating, Limit: 10}); !slices.Equal(got, []string{"G", "PG", "PG-13", "R", ""}) {
		t.Fatalf("ascending content rating %v", got)
	}
	if got := ratings(core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortContentRating, Desc: true, Limit: 10}); !slices.Equal(got, []string{"R", "PG-13", "PG", "G", ""}) {
		t.Fatalf("descending content rating %v", got)
	}
	if got := ratings(core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, Studios: []string{"sunbeam", "Harbor"}}, Sort: core.SortContentRating, Limit: 10}); !slices.Equal(got, []string{"G", "PG"}) {
		t.Fatalf("any of two studios %v", got)
	}
}
