package catalog

import (
	"context"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestEpisodeProjectionReusesBatchedShowRowsAcrossScopes(t *testing.T) {
	c := newChunkTestCatalog(t)
	defer c.Close()
	c.MetadataSources().Register(layoutSource{})
	ctx := t.Context()
	first, second := core.ShowKey(70), core.ShowKey(71)
	dvd := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}
	official := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	if err := c.UpsertDetailedTitles(ctx, []core.Title{
		{Key: first, Type: core.TypeShow, Title: "First", IDs: core.IDs{TMDB: 70, TVDB: 300}},
		{Key: second, Type: core.TypeShow, Title: "Second", IDs: core.IDs{TMDB: 71, TVDB: 310}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetEpisodeOrder(ctx, first, dvd); err != nil {
		t.Fatal(err)
	}
	c.SetEpisodeOrderBatchDefault(func(ctx context.Context, shows []core.Title) (map[core.RatingKey]EffectiveEpisodeOrder, error) {
		order := tmdbAired
		if core.CatalogViewerID(ctx) == 42 && core.DiscoveryRulesWaived(ctx) {
			order = official
		}
		out := make(map[core.RatingKey]EffectiveEpisodeOrder, len(shows))
		for _, show := range shows {
			if show.Title == "" || show.IDs.TVDB == 0 {
				t.Fatalf("default resolver lost stored show facts: %+v", show)
			}
			out[show.Key] = EffectiveEpisodeOrder{LibraryDefault: order}
		}
		return out, nil
	})

	measured, stats := store.WithQueryStats(reqmemo.WithPageSnapshot(ctx))
	stats.TrackAllStatements()
	c.PreloadStored(measured, []core.RatingKey{first, second, first})
	viewer := core.WithCatalogViewer(measured, &core.User{ID: 42, AllowedLibraries: []core.LibraryID{2}})
	direct := core.WithDirectLookup(viewer)
	project := func(ctx context.Context, key core.RatingKey, show core.RatingKey, tvdb int64, want core.EpisodeOrder) {
		t.Helper()
		// Older packed episode rows may lack the explicit show key.
		items := []core.Title{{Key: key, Type: core.TypeEpisode, Season: 2, Episode: 3}}
		if err := c.ProjectEpisodeTitles(ctx, items); err != nil {
			t.Fatal(err)
		}
		got := items[0]
		if got.Key != key || got.ShowKey != show || got.ShowIDs.TVDB != tvdb || got.ParentKey != key.Parent() ||
			got.Season != 2 || got.Episode != 3 || got.EpisodeOrder != want {
			t.Fatalf("projected episode = %+v, want show %s, TVDB %d and order %+v", got, show, tvdb, want)
		}
	}
	a, b := core.EpisodeKey(70, 2, 3), core.EpisodeKey(71, 2, 3)
	project(viewer, b, second, 310, tmdbAired)
	project(direct, b, second, 310, official)
	project(direct, a, first, 300, dvd)
	countReads := func(want int64) {
		t.Helper()
		var got int64
		for _, stmt := range stats.Statements() {
			if strings.Contains(stmt.SQL, "LEFT JOIN catalog_episode_order o ON o.show_key=t.key") {
				got += stmt.Count
			}
		}
		if got != want {
			t.Fatalf("stored show-order reads = %d, want %d", got, want)
		}
	}
	countReads(1)

	// A write must invalidate the shared rows as well as the scoped decisions.
	if err := c.SetEpisodeOrder(ctx, first, core.EpisodeOrder{}); err != nil {
		t.Fatal(err)
	}
	project(direct, a, first, 300, official)
	countReads(2)
}
