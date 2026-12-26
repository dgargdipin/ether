package catalog

import (
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestLeafPageScopesAiredSeasonsToShow(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	aired, future := now.Add(-time.Hour), now.Add(time.Hour)

	show := core.Title{Key: core.ShowKey(101), Type: core.TypeShow, Title: "Show with seasons", Released: aired, LastAirDate: aired}
	seasonless := core.Title{Key: core.ShowKey(102), Type: core.TypeShow, Title: "Show without seasons", Released: aired, LastAirDate: aired}
	regular, special := core.EpisodeKey(101, 1, 1), core.EpisodeKey(101, 0, 1)
	seasonlessEpisode := core.EpisodeKey(102, 2, 1)
	for _, item := range []core.Title{
		show, seasonless,
		{Key: core.SeasonKey(101, 0), Type: core.TypeSeason, ShowKey: show.Key, Season: 0, Title: "Specials", Released: aired},
		{Key: core.SeasonKey(101, 1), Type: core.TypeSeason, ShowKey: show.Key, Season: 1, Title: "Season 1", Released: now},
		{Key: core.SeasonKey(101, 2), Type: core.TypeSeason, ShowKey: show.Key, Season: 2, Title: "Future season", Released: future},
		{Key: core.SeasonKey(103, 2), Type: core.TypeSeason, ShowKey: core.ShowKey(103), Season: 2, Title: "Other show's aired season", Released: aired},
		{Key: regular, Type: core.TypeEpisode, ShowKey: show.Key, Season: 1, Episode: 1, Title: "Regular episode", Released: aired},
		{Key: special, Type: core.TypeEpisode, ShowKey: show.Key, Season: 0, Episode: 1, Title: "Special episode", Released: aired},
		{Key: core.EpisodeKey(101, 2, 1), Type: core.TypeEpisode, ShowKey: show.Key, Season: 2, Episode: 1, Title: "Aired episode of future season", Released: aired},
		{Key: seasonlessEpisode, Type: core.TypeEpisode, ShowKey: seasonless.Key, Season: 2, Episode: 1, Title: "Episode without season metadata", Released: aired},
	} {
		if err := c.UpsertTitle(ctx, item, item.Type == core.TypeShow); err != nil {
			t.Fatalf("upsert %v: %v", item.Key, err)
		}
	}

	c.cacheMu.Lock()
	for _, parent := range []core.Title{show, seasonless} {
		c.grandCache[parent.Key] = cachedBrowse{completeEpisodes: true, gen: c.writeGen.Load(), minute: c.minuteBucket()}
	}
	c.cacheMu.Unlock()

	for _, tc := range []struct {
		name          string
		parent        core.Title
		offset, limit int
		total         int
		keys          []core.RatingKey
	}{
		{"full page", show, 0, 10, 2, []core.RatingKey{regular, special}},
		{"second page", show, 1, 1, 2, []core.RatingKey{special}},
		{"count only", show, 0, 0, 2, nil},
		{"seasonless mirror", seasonless, 0, 10, 1, []core.RatingKey{seasonlessEpisode}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, handled, err := c.LeafPage(ctx, tc.parent, core.Filter{}, tc.offset, tc.limit)
			if err != nil || !handled {
				t.Fatalf("LeafPage handled=%v err=%v", handled, err)
			}
			var keys []core.RatingKey
			for _, item := range page.Items {
				keys = append(keys, item.Key)
			}
			if page.Total != tc.total || !page.TotalExact || !slices.Equal(keys, tc.keys) {
				t.Fatalf("LeafPage total=%d exact=%v keys=%v, want exact total=%d keys=%v",
					page.Total, page.TotalExact, keys, tc.total, tc.keys)
			}
		})
	}
}
