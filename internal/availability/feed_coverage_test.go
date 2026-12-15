package availability

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPlayableDiscoveryUsesReleaseDatesForKindsWithoutAFeed(t *testing.T) {
	for _, tc := range []struct {
		name       string
		feeds      []core.ReleaseFeed
		movies, tv bool
	}{
		{name: "no indexers"},
		{name: "search-only", feeds: []core.ReleaseFeed{{ID: "search", Supported: false}}},
		{name: "movie feed", feeds: []core.ReleaseFeed{{ID: "feed", Supported: true, Categories: []int{2040}}}, movies: true},
		{name: "TV feed", feeds: []core.ReleaseFeed{{ID: "feed", Supported: true, Categories: []int{5040}}}, tv: true},
		{name: "both", feeds: []core.ReleaseFeed{{ID: "feed", Supported: true}}, movies: true, tv: true},
		{name: "custom TV categories", feeds: []core.ReleaseFeed{{ID: "feed", Supported: true, Categories: []int{12345}, MediaTypes: []core.MediaType{core.TypeEpisode}}}, tv: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := setup(t)
			x.f.sources = tc.feeds
			ctx := t.Context()
			movie := x.cat.titles[core.MovieKey(1)]
			show := core.Title{Key: core.ShowKey(2), Type: core.TypeShow, Released: x.now.Add(-time.Hour)}
			episode := core.Title{Key: core.EpisodeKey(2, 1, 1), Type: core.TypeEpisode, Released: show.Released, ShowKey: show.Key}
			x.cat.titles[show.Key] = show
			x.cat.titles[episode.Key] = episode

			for _, item := range []struct {
				title core.Title
				gated bool
			}{{movie, tc.movies}, {show, true}, {episode, tc.tv}} {
				got := x.s.FilterDiscovery(ctx, []core.Title{item.title})
				wantCode := "release_date"
				if item.gated {
					wantCode = "waiting"
				}
				explain, err := x.s.Explain(ctx, item.title.Key)
				if (len(got) == 0) != item.gated || err != nil || explain.Code != wantCode {
					t.Errorf("%s: visible=%v, explanation=%+v, error=%v, want %q", item.title.Type, len(got) > 0, explain, err, wantCode)
				}
			}

			filter, err := x.s.PagingFilter(ctx, core.Filter{})
			if err != nil || (filter.MovieGateCutoff != 0) != tc.movies ||
				filter.ShowGateCutoff == 0 || filter.GateShowAired == tc.tv || (filter.EpisodeGateCutoff != 0) != tc.tv {
				t.Fatalf("paging filter=%+v, err=%v", filter, err)
			}
		})
	}
}
