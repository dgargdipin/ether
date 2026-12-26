package experience

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestRandomFallbackSortDoesNotDependOnInputOrder(t *testing.T) {
	ctx := core.WithBrowseScope(t.Context(), "random-fallback")
	var titles []core.Title
	for i := int64(1); i <= 24; i++ {
		titles = append(titles, core.Title{Key: core.MovieKey(i)})
	}
	reversed, original := slices.Clone(titles), slices.Clone(titles)
	slices.Reverse(reversed)
	q := frontend.ItemQuery{Sort: core.SortRandom}
	s := &Service{}
	for _, list := range [][]core.Title{titles, reversed} {
		if err := s.sortTitles(ctx, list, q); err != nil {
			t.Fatal(err)
		}
	}
	equalKey := func(a, b core.Title) bool { return a.Key == b.Key }
	if slices.EqualFunc(titles, original, equalKey) || !slices.EqualFunc(titles, reversed, equalKey) {
		t.Fatal("fallback did not produce a stable shuffled order")
	}
}
