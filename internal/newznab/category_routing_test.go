package newznab

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestAnimeOnlyFromConfiguredCategories(t *testing.T) {
	caps := &Caps{Categories: []int{2000, 5000, 5070}, AnimeCategories: []int{5070}}
	cfg := config.Indexer{ID: "source", TVCategories: []int{5000}, MovieCategories: []int{5070}}
	if !animeOnly(cfg, caps) {
		t.Fatal("both lists use only anime categories or their parents")
	}
	req := core.SearchRequest{Type: core.TypeMovie, Title: "Example"}
	if got := routedCategories(cfg, caps, req); len(got) != 0 {
		t.Fatalf("non-anime search routed to anime-only source: %v", got)
	}

	configuredKey := cacheKey(New(cfg, nil, Options{}), req)
	cfg.MovieCategories = nil
	if animeOnly(cfg, caps) {
		t.Fatal("a single category list must not override general caps")
	}
	if configuredKey == cacheKey(New(cfg, nil, Options{}), req) {
		t.Fatal("different category preferences shared a search cache key")
	}
	cfg.MovieCategories = []int{5070, 2000}
	if animeOnly(cfg, caps) {
		t.Fatal("a general category must prevent anime-only inference")
	}
}
