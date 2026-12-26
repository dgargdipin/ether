package catalog

import (
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestExactStoredSeasonListingAdmissionAndTotals(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	ctx := core.WithExactListingTotal(t.Context())
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	older, past, future := now.AddDate(0, 0, -2), now.AddDate(0, 0, -1), now.AddDate(0, 0, 1)
	upsert := func(title core.Title, browsable bool) {
		t.Helper()
		if err := c.UpsertTitle(ctx, title, browsable); err != nil {
			t.Fatalf("upsert %s %d: %v", title.Type, title.Key, err)
		}
	}
	for _, show := range []struct {
		id       int64
		rating   string
		released time.Time
		adult    bool
	}{
		{101, "TV-PG", older, false},
		{102, "TV-MA", older, false},
		{103, "TV-PG", older, true},
		{104, "TV-PG", future, false},
	} {
		upsert(core.Title{
			Key: core.ShowKey(show.id), IDs: core.IDs{TMDB: show.id}, Type: core.TypeShow,
			Title: "Series", ContentRating: show.rating, Released: show.released, Adult: show.adult,
		}, true)
	}
	season := func(show int64, number int, title string, released time.Time) core.RatingKey {
		key := core.SeasonKey(show, number)
		upsert(core.Title{
			Key: key, Type: core.TypeSeason, ShowKey: core.ShowKey(show), Season: number,
			Title: title, ChildCount: 1, Released: released,
		}, false)
		return key
	}
	episode := func(show int64, number int, released time.Time, adult bool) {
		upsert(core.Title{
			Key: core.EpisodeKey(show, number, 1), Type: core.TypeEpisode, ShowKey: core.ShowKey(show),
			Season: number, Episode: 1, Title: "Episode", Released: released, Adult: adult,
		}, false)
	}
	var undated time.Time
	special := season(101, 0, "Bonus episodes", undated)
	episode(101, 0, past, false)
	aired := season(101, 1, "Season one", past)
	episode(101, 1, now, false)
	summary := season(101, 2, "Season two", older)
	season(101, 3, "Season with adult episode", older)
	episode(101, 3, past, true)
	season(101, 4, "Season with undated episode", past)
	episode(101, 4, undated, false)
	season(101, 5, "Undated regular season", undated)
	episode(101, 5, past, false)
	season(101, 6, "Future season", future)
	episode(101, 6, past, false)
	namedSpecial := season(101, 7, " SpEcIaLs ", older)
	mature := season(102, 1, "Mature series season", past)
	season(103, 1, "Adult series season", past)
	season(104, 1, "Future series season", past)

	check := func(t *testing.T, filter core.Filter, want ...core.RatingKey) {
		t.Helper()
		filter.Type = core.TypeSeason
		const limit = 2
		for offset := 0; ; offset = min(offset+limit, len(want)) {
			page, err := c.BrowseStoredSeasons(ctx, core.BrowseQuery{
				Filter: filter, Sort: core.SortKey, Limit: limit, Offset: offset,
			})
			if err != nil {
				t.Fatalf("browse at offset %d: %v", offset, err)
			}
			keys := make([]core.RatingKey, len(page.Items))
			for i, item := range page.Items {
				keys[i] = item.Key
			}
			window := want[offset:min(offset+limit, len(want))]
			if page.Total != len(want) || !slices.Equal(keys, window) {
				t.Fatalf("offset %d: keys %v, total %d; want %v, total %d", offset, keys, page.Total, window, len(want))
			}
			if offset == len(want) {
				break
			}
		}
		if total, err := c.CountStoredSeasons(ctx, filter); err != nil || total != len(want) {
			t.Fatalf("count = %d, %v; want %d", total, err, len(want))
		}
	}

	t.Run("release and parent admission", func(t *testing.T) {
		check(t, core.Filter{}, special, aired, summary, namedSpecial, mature)
	})
	t.Run("parent content rating and specials policy", func(t *testing.T) {
		filter := core.Filter{MaxContentRating: "TV-PG", IndexedSeasons: &core.IndexedSeasonFilter{ShowSpecials: true}}
		check(t, filter, special, aired, summary, namedSpecial)
		filter.IndexedSeasons = &core.IndexedSeasonFilter{ShowSpecials: false}
		check(t, filter, aired, summary)
	})
	t.Run("season release filter", func(t *testing.T) {
		check(t, core.Filter{ReleasedFilters: []core.DateFilter{{Op: ">=", Unix: past.Unix()}}}, aired, mature)
	})
	t.Run("included seasons and excluded parent and child", func(t *testing.T) {
		check(t, core.Filter{
			IncludeKeys: []core.RatingKey{special, aired, summary, mature, core.SeasonKey(103, 1)},
			ExcludeKeys: []core.RatingKey{summary, core.ShowKey(102)},
		}, special, aired)
	})
	t.Run("mirror writes update the total in the same minute", func(t *testing.T) {
		episode(101, 2, future, false)
		check(t, core.Filter{}, special, aired, namedSpecial, mature)
		episode(101, 2, past, false)
		check(t, core.Filter{}, special, aired, summary, namedSpecial, mature)
	})
}
