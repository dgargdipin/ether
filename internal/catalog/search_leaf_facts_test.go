package catalog

import (
	"context"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSearchLeafFallbackBatchesSeriesFactsAndLibraryMembership(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	defer c.Close()
	c.MetadataSources().Register(layoutSource{})

	var shows, episodes []core.Title
	for _, id := range []int64{70, 71, 72} {
		show := core.Title{
			Key: core.ShowKey(id), Type: core.TypeShow, Title: "Search series",
			IDs: core.IDs{TMDB: id}, ContentRating: "PG", AlternativeTitles: []string{"Series alias"},
		}
		if id != 71 {
			show.Genres = []string{"Drama"}
		}
		shows = append(shows, show)
		if err := c.UpsertDetailedTitles(ctx, []core.Title{
			show,
			{Key: core.SeasonKey(id, 1), Type: core.TypeSeason, ShowKey: show.Key, Season: 1, ChildCount: 7},
			{Key: core.SeasonKey(id, 2), Type: core.TypeSeason, ShowKey: show.Key, Season: 2, ChildCount: 9},
		}); err != nil {
			t.Fatal(err)
		}
		episodes = append(episodes, core.Title{
			Key: core.EpisodeKey(id, 2, 3), Type: core.TypeEpisode, ShowKey: show.Key, Season: 2, Episode: 3,
		})
	}

	filter := core.Filter{Type: core.TypeShow, Genres: []string{"Drama"}}
	library := EffectiveEpisodeOrder{LibraryDefault: tmdbAired, LibraryID: 2}
	c.SetEpisodeOrderDefault(func(ctx context.Context, show *core.Title) (EffectiveEpisodeOrder, error) {
		members, err := c.TitlesInFilter(ctx, filter, []core.RatingKey{show.Key})
		if members[show.Key] {
			return library, err
		}
		return EffectiveEpisodeOrder{}, err
	})
	c.SetEpisodeOrderBatchDefault(func(ctx context.Context, shows []core.Title) (map[core.RatingKey]EffectiveEpisodeOrder, error) {
		keys := make([]core.RatingKey, 0, len(shows))
		for _, show := range shows {
			keys = append(keys, show.Key)
		}
		members, err := c.TitlesInFilter(ctx, filter, keys)
		defaults := make(map[core.RatingKey]EffectiveEpisodeOrder, len(members))
		for key := range members {
			defaults[key] = library
		}
		return defaults, err
	})

	measured, stats := store.WithQueryStats(core.WithSearchMemo(ctx))
	stats.TrackAllStatements()
	measured = c.PrepareSearchLeafFacts(measured, []core.RatingKey{shows[0].Key, shows[1].Key, shows[2].Key, shows[0].Key})
	for i, show := range shows {
		order, err := c.effectiveEpisodeOrder(measured, &show)
		if err != nil || order.Order != tmdbAired || (order.LibraryID == library.LibraryID) != (i != 1) {
			t.Fatalf("show %s: unexpected order or membership: %+v, %v", show.Key, order, err)
		}
		item := episodes[i : i+1]
		if err := c.hydrateShows(measured, item); err != nil {
			t.Fatal(err)
		}
		ep := item[0]
		if ep.AbsoluteEpisode != 10 || ep.ContentRating != "PG" || len(ep.ShowAlternativeTitles) != 1 || ep.ShowAlternativeTitles[0] != "Series alias" {
			t.Fatalf("lost inherited facts or episode numbering: %+v", ep)
		}
	}

	var seriesReads, memberReads int64
	membershipProbe := "SELECT t.key FROM keys CROSS JOIN catalog_titles t ON t.key=keys.value"
	if store.DialectOf(c.db) == store.Postgres {
		membershipProbe = "CROSS JOIN LATERAL (SELECT t.key FROM catalog_titles t WHERE t.key=keys.key"
	}
	for _, stmt := range stats.Statements() {
		switch {
		case strings.Contains(stmt.SQL, "WITH wanted(key,through_season)"):
			seriesReads += stmt.Count
		case strings.Contains(stmt.SQL, membershipProbe):
			memberReads += stmt.Count
		}
	}
	if seriesReads != 1 || memberReads != 1 {
		t.Fatalf("fallback used %d series reads and %d membership reads, want one of each", seriesReads, memberReads)
	}

	shows[0].ContentRating = "TV-MA"
	if err := c.UpsertDetailedTitle(ctx, shows[0]); err != nil {
		t.Fatal(err)
	}
	episode := core.Title{Type: core.TypeEpisode, ShowKey: shows[0].Key, Season: 2, Episode: 3}
	updated := []core.Title{episode}
	if err := c.hydrateShows(measured, updated); err != nil || updated[0].ContentRating != "TV-MA" {
		t.Fatalf("series policy after catalogue write: rating %q, error %v", updated[0].ContentRating, err)
	}
}
