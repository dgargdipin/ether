package newznab

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func queries(attempts []map[string][]string) []string {
	var out []string
	for _, a := range attempts {
		if q := a["q"]; len(q) > 0 && a["t"][0] == "search" {
			out = append(out, q[0])
		}
	}
	return out
}

func TestAnimeEpisodesAlsoSearchAbsoluteNumbers(t *testing.T) {
	c := New(config.Indexer{Name: "ix", URL: "https://ix.example", Enabled: true, Protocol: "torrent"}, nil, Options{})
	req := core.SearchRequest{Type: core.TypeEpisode, Title: "One Piece", Season: 21, Episode: 180, AbsoluteEpisode: 1071, Anime: true}
	var got []map[string][]string
	for _, a := range c.searchAttempts(req, nil) {
		got = append(got, a)
	}
	found := false
	for _, q := range queries(got) {
		found = found || q == "One Piece 1071"
	}
	if !found {
		t.Fatalf("no absolute query in %v", queries(got))
	}
	for _, tc := range []struct {
		title           string
		absolute, total int
		want            string
		unknownWants    []string
	}{
		{"Naruto Shippuden", 90, 500, "Naruto Shippuden 090", []string{"Naruto Shippuden 090", "Naruto Shippuden 90"}},
		{"Short Anime", 5, 8, "Short Anime 05", []string{"Short Anime 05"}},
		{"Seasonal Anime", 5, 24, "Seasonal Anime 05", []string{"Seasonal Anime 05"}},
		{"One Piece", 90, 1200, "One Piece 0090", []string{"One Piece 090", "One Piece 90"}},
		{"One Piece", 1090, 1200, "One Piece 1090", []string{"One Piece 1090"}},
	} {
		episode := core.SearchRequest{Type: core.TypeEpisode, Title: tc.title, Season: 1, Episode: tc.absolute, AbsoluteEpisode: tc.absolute, Anime: true}
		withoutCount := c.searchAttempts(episode, nil)
		var unknownQueries []string
		for _, a := range withoutCount {
			if a.Get("t") == "search" {
				unknownQueries = append(unknownQueries, a.Get("q"))
			}
		}
		for _, uq := range tc.unknownWants {
			if !slices.Contains(unknownQueries, uq) {
				t.Fatalf("%s (unknown count): missing %q in %v", tc.title, uq, unknownQueries)
			}
		}
		oldKey := cacheKey(c, episode)
		episode.ShowEpisodeCount = tc.total
		attempts := c.searchAttempts(episode, nil)
		wantHits := 0
		for _, a := range attempts {
			if a.Get("q") == tc.want {
				wantHits++
			}
		}
		if wantHits != 1 {
			t.Errorf("%s: got %d matching queries, want one (%v)", tc.want, wantHits, attempts)
		}
		changed := tc.total >= 100 && tc.absolute == 90
		if (cacheKey(c, episode) != oldKey) != changed {
			t.Errorf("%s: unexpected cache key change", tc.want)
		}
	}

	// The same episode without the anime flag searches exactly as before.
	plain := req
	plain.Anime = false
	plain.ShowEpisodeCount = 1200
	for _, a := range c.searchAttempts(plain, nil) {
		if q := a.Get("q"); q == "One Piece 1071" {
			t.Fatal("non-anime request searched an absolute number")
		}
	}
	if cacheKey(c, plain) == cacheKey(c, req) {
		t.Fatal("anime request shares the plain request's cache entry")
	}
	plain.AbsoluteEpisode = 0
	if cacheKey(c, plain) != cacheKey(c, core.SearchRequest{Type: core.TypeEpisode, Title: "One Piece", Season: 21, Episode: 180}) {
		t.Fatal("non-anime cache key depends on new fields")
	}
	// Later seasons without a catalogue count are not guessed.
	unknown := req
	unknown.AbsoluteEpisode = 0
	for _, a := range c.searchAttempts(unknown, nil) {
		if q := a.Get("q"); q == "One Piece 180" {
			t.Fatal("season episode searched as an absolute number")
		}
	}
}

func TestShippudenAnimeEpisodeQueriesAndRescue(t *testing.T) {
	c := New(config.Indexer{Name: "althub", URL: "https://althub.example", Enabled: true, Protocol: "usenet"}, nil, Options{})
	req := core.SearchRequest{
		Type:              core.TypeEpisode,
		IDs:               core.IDs{TMDB: 31910, TVDB: 79824, IMDB: "tt0988824"},
		EpisodeSource:     core.MetadataTVDB,
		EpisodeOrder:      core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired},
		Title:             "Naruto Shippūden",
		OriginalTitle:     "ナルト 疾風伝",
		AlternativeTitles: []string{"Naruto: Hurricane Chronicles"},
		Year:              2007,
		Season:            5,
		Episode:           3,
		AbsoluteEpisode:   91,
		ShowEpisodeCount:  500,
		Anime:             true,
	}

	var got []string
	for _, a := range c.searchAttempts(req, nil) {
		if a.Get("t") == "search" {
			got = append(got, a.Get("q"))
		}
	}
	for _, want := range []string{
		"Naruto Shippūden 091",
		"Naruto Shippuden 091",
		"ナルト 疾風伝 091",
	} {
		if !slices.Contains(got, want) {
			t.Fatalf("missing query %q in %v", want, got)
		}
	}
	for _, unwanted := range []string{
		"Naruto Shippūden 91",
		"Naruto Shippuden 91",
		"ナルト 疾風伝 91",
	} {
		if slices.Contains(got, unwanted) {
			t.Fatalf("unpadded query %q sent despite ShowEpisodeCount=500: %v", unwanted, got)
		}
	}

	var rescue []string
	for _, a := range c.rescueAttempts(req, nil, false) {
		if a.Get("t") == "search" {
			rescue = append(rescue, a.Get("q"))
		}
	}
	if !slices.Contains(rescue, "Naruto Hurricane Chronicles 091") {
		t.Fatalf("rescue attempts missing padded alias query in %v", rescue)
	}

	// Unknown series total on a later season must query both 091 and 91 (091 first),
	// and use a distinct cache key from ShowEpisodeCount=500 and ShowEpisodeCount=99.
	unknownTotal := req
	unknownTotal.ShowEpisodeCount = 0
	var unknownGot []string
	for _, a := range c.searchAttempts(unknownTotal, nil) {
		if a.Get("t") == "search" {
			unknownGot = append(unknownGot, a.Get("q"))
		}
	}
	idx091 := slices.Index(unknownGot, "Naruto Shippuden 091")
	idx91 := slices.Index(unknownGot, "Naruto Shippuden 91")
	if idx091 < 0 || idx91 < 0 || idx091 >= idx91 {
		t.Fatalf("unknown total queries = %v, want 091 before 91", unknownGot)
	}

	shortTotal := req
	shortTotal.ShowEpisodeCount = 99
	k500 := cacheKey(c, req)
	k0 := cacheKey(c, unknownTotal)
	k99 := cacheKey(c, shortTotal)
	if k500 == k0 || k500 == k99 || k0 == k99 {
		t.Fatalf("cache keys collided: k500=%s k0=%s k99=%s", k500, k0, k99)
	}
}
