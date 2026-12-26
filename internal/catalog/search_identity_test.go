package catalog

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestCanonicalSearchPagePrefersExplicitTMDB(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	first := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "First", IDs: core.IDs{TMDB: 1, IMDB: "tt0000001"}}
	other := core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Other", IDs: core.IDs{TMDB: 2, IMDB: "tt0000002"}}
	if err := c.upsertMany(ctx, []core.Title{first, other}, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	byTMDB, byIMDb, conflicting := core.PluginKey(1), core.PluginKey(2), core.PluginKey(3)
	candidates := []core.Title{
		first,
		{Key: byTMDB, Type: core.TypeMovie, IDs: core.IDs{TMDB: 1, IMDB: other.IDs.IMDB}},
		other,
		{Key: byIMDb, Type: core.TypeMovie, IDs: core.IDs{IMDB: other.IDs.IMDB}},
		{Key: conflicting, Type: core.TypeMovie, IDs: core.IDs{TMDB: 999, IMDB: other.IDs.IMDB}},
		{Key: core.PluginKey(4), Type: core.TypeMovie, IDs: core.IDs{TMDB: 999}},
	}
	got, err := c.readSearchRootPage(ctx, "First", nil, candidates, nil, nil, core.SearchPageOrder{Sort: core.SortKey}, 1, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]core.RatingKey, len(got.Items))
	for i, title := range got.Items {
		keys[i] = title.Key
	}
	want := []core.RatingKey{other.Key, conflicting}
	if got.Total != 3 || got.ExactTitlePrefix != 1 || !slices.Equal(keys, want) {
		t.Fatalf("keys = %v, total = %d, exact prefix = %d; want %v, 3, 1", keys, got.Total, got.ExactTitlePrefix, want)
	}
}
