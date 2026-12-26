package experience

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestMultiTermSearchRanksAndDropsFallbacks(t *testing.T) {
	film := core.Title{Key: core.MovieKey(1), Title: "Big Buck Bunny", SearchScore: 0.62}
	weak := core.Title{Key: core.PluginKey(1), Title: "Bunny Hop Show", SearchScore: 0.68}
	full := core.Title{Key: core.PluginKey(2), Title: "The Making of Big Buck Bunny", SearchScore: 0.60}

	for _, query := range []string{"big buck bunny", "big buk bunny"} {
		got := mergeKeywordSearch(context.Background(), query, []core.Title{film}, []core.Title{weak, full})
		if len(got) != 3 || got[0].Key != film.Key || got[1].Key != full.Key || got[2].Key != weak.Key {
			t.Fatalf("%q ordered keys = %v", query, searchResultKeys(got))
		}
	}

	pluginHits := []core.Title{weak}
	for i := 0; i < searchFullMatchCutoff-1; i++ {
		hit := full
		hit.Key = core.PluginKey(int64(i + 2))
		pluginHits = append(pluginHits, hit)
	}
	got := mergeKeywordSearch(context.Background(), "big buck bunny", []core.Title{film}, pluginHits)
	if len(got) != searchFullMatchCutoff || slices.Contains(searchResultKeys(got), weak.Key) {
		t.Fatalf("ordered keys after cutoff = %v", searchResultKeys(got))
	}
}

func searchResultKeys(items []core.Title) []core.RatingKey {
	keys := make([]core.RatingKey, len(items))
	for i, item := range items {
		keys[i] = item.Key
	}
	return keys
}
