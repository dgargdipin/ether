package cardigann

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestShippudenAnimeEpisodeQueries(t *testing.T) {
	def := loadDef(t, "nyaasi.yml")
	r := testRunner(t, def, "https://nyaa.example", runnerSetup{settings: map[string]string{
		"prefer_magnet_links": "true", "cat-id": "0_0", "sort": "id", "type": "desc", "filter-id": "0",
	}})
	req := core.SearchRequest{
		Type:             core.TypeEpisode,
		Title:            "Naruto Shippūden",
		OriginalTitle:    "ナルト 疾風伝",
		Season:           5,
		Episode:          3,
		AbsoluteEpisode:  91,
		ShowEpisodeCount: 500,
		Anime:            true,
	}

	var keywords []string
	for _, q := range r.fallbackAttempts(req, nil, []int{5070}) {
		keywords = append(keywords, q.keywords)
	}
	for _, want := range []string{
		"Naruto Shippūden 091",
		"Naruto Shippuden 091",
		"ナルト 疾風伝 091",
	} {
		if !slices.Contains(keywords, want) {
			t.Fatalf("missing Cardigann fallback query %q in %v", want, keywords)
		}
	}
	for _, unwanted := range []string{
		"Naruto Shippūden 91",
		"Naruto Shippuden 91",
		"ナルト 疾風伝 91",
	} {
		if slices.Contains(keywords, unwanted) {
			t.Fatalf("unpadded query %q emitted despite ShowEpisodeCount=500: %v", unwanted, keywords)
		}
	}

	// Unknown series total on a later season must query both 091 and 91 (091 first).
	unknown := req
	unknown.ShowEpisodeCount = 0
	var unknownKeywords []string
	for _, q := range r.fallbackAttempts(unknown, nil, []int{5070}) {
		unknownKeywords = append(unknownKeywords, q.keywords)
	}
	idx091 := slices.Index(unknownKeywords, "Naruto Shippuden 091")
	idx91 := slices.Index(unknownKeywords, "Naruto Shippuden 91")
	if idx091 < 0 || idx91 < 0 || idx091 >= idx91 {
		t.Fatalf("unknown total Cardigann queries = %v, want 091 before 91", unknownKeywords)
	}
}
