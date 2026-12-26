package overlays

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/ratings"
)

func TestBuiltinRatingIconsRender(t *testing.T) {
	for _, tc := range []struct {
		source string
		value  float64
		scale  float64
		state  string
		asset  string
	}{
		{source: "imdb", value: 8, scale: 10, asset: "imdb"},
		{source: "metacritic", value: 80, scale: 100, asset: "metacritic"},
		{source: "letterboxd", value: 4, scale: 5, asset: "letterboxd"},
		{source: "tmdb", value: 8, scale: 10, asset: "tmdb"},
		{source: "trakt", value: 80, scale: 100, asset: "trakt"},
		{source: "anilist", value: 8, scale: 10, asset: "anilist"},
		{source: "kitsu", value: 8, scale: 10, asset: "kitsu"},
		{source: "mal", value: 8, scale: 10, asset: "myanimelist"},
		{source: "myanimelist", value: 8, scale: 10, asset: "myanimelist"},
		{source: "tomatoes", value: 60, scale: 100, asset: "rt-fresh"},
		{source: "tomatoes", value: 59, scale: 100, asset: "rt-rotten"},
		{source: "tomatoes", value: 95, scale: 100, asset: "rt-fresh"},
		{source: "rt_critic", value: 72, scale: 100, state: "certified", asset: "rt-certified"},
		{source: "popcorn", value: 60, scale: 100, asset: "rt-hot"},
		{source: "rt_audience", value: 59, scale: 100, asset: "rt-stale"},
	} {
		t.Run(tc.source+"/"+tc.asset, func(t *testing.T) {
			badge := ratings.Badge{Source: tc.source, Value: tc.value, Scale: tc.scale, State: tc.state}
			svg := builtinRatingIcon(badge)
			want, err := ratingIconAssets.ReadFile("rating_icons/" + tc.asset + ".svg")
			if err != nil || svg != string(want) {
				t.Fatalf("expected %s.svg for %+v, asset read error %v", tc.asset, badge, err)
			}
			run := ratingRunForLabel(context.Background(), "source fallback", ratingIcon{Score: "score", SVG: svg})
			if run.icon == nil || run.text != "score" {
				t.Fatalf("%s.svg fell back to text", tc.asset)
			}
		})
	}
}
