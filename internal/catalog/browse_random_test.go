package catalog

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A plain Random order (what Jellyfin and Emby send) is the indexed shuffle
// of the whole library: the pages of one scope share a seed and together
// list every title once, and a new first page draws a new order.
func TestBrowsePlainRandomShufflesTheWholeLibrary(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	const n = 60
	for i := range n {
		ti := core.Title{
			Key: core.MovieKey(int64(7000 + i)), Type: core.TypeMovie, IDs: core.IDs{TMDB: int64(7000 + i)},
			Title: fmt.Sprintf("Movie %02d", i), SortTitle: fmt.Sprintf("movie %02d", i), Popularity: float64(i), Released: time.Unix(1_600_000_000, 0),
		}
		if err := c.UpsertTitle(ctx, ti, true); err != nil {
			t.Fatal(err)
		}
	}
	page := func(ctx context.Context, offset int) []core.RatingKey {
		t.Helper()
		got, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortRandom, Offset: offset, Limit: 20, NoTotal: true})
		if err != nil {
			t.Fatal(err)
		}
		keys := make([]core.RatingKey, 0, len(got.Items))
		for _, x := range got.Items {
			keys = append(keys, x.Key)
		}
		return keys
	}

	scoped := core.WithBrowseScope(ctx, "jellyfin-random-test")
	var all []core.RatingKey
	for offset := 0; offset < n; offset += 20 {
		all = append(all, page(scoped, offset)...)
	}
	seen := map[core.RatingKey]bool{}
	for _, k := range all {
		if seen[k] {
			t.Fatalf("pages of one shuffle repeated %v", k)
		}
		seen[k] = true
	}
	if len(seen) != n {
		t.Fatalf("pages listed %d titles, want all %d", len(seen), n)
	}

	popular := make([]core.RatingKey, 0, 20)
	for i := n - 1; i >= n-20; i-- {
		popular = append(popular, core.MovieKey(int64(7000+i)))
	}
	first := all[:20]
	differs := false
	for range 5 {
		if again := page(scoped, 0); !slices.Equal(again, first) {
			differs = true
			break
		}
	}
	if !differs {
		t.Fatal("a new first page kept the same order")
	}
	if slices.Equal(first, popular) {
		t.Fatal("Random returned the most popular titles in order")
	}
}

func TestBrowsePlainRandomUsesStoredChildShuffle(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	released := time.Unix(1_600_000_000, 0)
	show := core.Title{Key: core.ShowKey(77), Type: core.TypeShow, Title: "Show", Released: released, IDs: core.IDs{TMDB: 77}}
	if err := c.UpsertDetailedTitle(ctx, show); err != nil {
		t.Fatal(err)
	}
	const count = 12
	for n := 1; n <= count; n++ {
		children := []core.Title{
			{Key: core.SeasonKey(77, n), Type: core.TypeSeason, ShowKey: show.Key, Season: n, Title: "Season", Released: released},
			{Key: core.EpisodeKey(77, n, 1), Type: core.TypeEpisode, ShowKey: show.Key, Season: n, Episode: 1, Title: "Episode", Released: released},
		}
		for _, child := range children {
			if err := c.UpsertTitle(ctx, child, false); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, typ := range []core.MediaType{core.TypeEpisode, core.TypeSeason} {
		t.Run(string(typ), func(t *testing.T) {
			ctx := core.WithBrowseScope(ctx, "random-children-"+string(typ))
			query := core.BrowseQuery{Filter: core.Filter{Type: typ}, Limit: count, NoTotal: true}
			plain, err := c.Browse(ctx, query)
			if err != nil || len(plain.Items) != count {
				t.Fatalf("plain browse: %d children, %v", len(plain.Items), err)
			}
			query.Sort = core.SortRandom
			for range 8 {
				random, err := c.Browse(ctx, query)
				if err != nil || len(random.Items) != count {
					t.Fatalf("random browse: %d children, %v", len(random.Items), err)
				}
				if !slices.EqualFunc(plain.Items, random.Items, func(a, b core.Title) bool { return a.Key == b.Key }) {
					return
				}
			}
			t.Fatal("Random kept the default child order")
		})
	}
}
