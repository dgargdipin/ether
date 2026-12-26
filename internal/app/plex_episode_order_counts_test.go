package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

type plexDVDCountSource struct{ toggleTestPluginMetadataSource }

func (*plexDVDCountSource) Seasons(context.Context, core.ProviderRef, core.EpisodeOrder) ([]core.SeasonSummary, error) {
	return []core.SeasonSummary{{Season: 0, Title: "Specials", EpisodeCount: 1}, {Season: 1, Title: "DVD Season", EpisodeCount: 2}}, nil
}

func (*plexDVDCountSource) Episodes(_ context.Context, _ core.ProviderRef, _ core.EpisodeOrder, season int) ([]core.EpisodeDetail, error) {
	episode := func(id string, tmdb int64, number int, title string) core.EpisodeDetail {
		return core.EpisodeDetail{
			Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: id, Type: core.TypeEpisode},
			IDs: core.IDs{TMDB: tmdb}, Season: season, Episode: number, Title: title, AirDate: "2020-01-01",
		}
	}
	switch season {
	case 0:
		return []core.EpisodeDetail{episode("7000", 1000, 1, "Special")}, nil
	case 1:
		return []core.EpisodeDetail{episode("7001", 1001, 1, "First"), episode("7006", 0, 2, "DVD bonus")}, nil
	default:
		return nil, core.ErrNotFound
	}
}

func TestPlexShowCountsFollowActiveAndClearedEpisodeOrder(t *testing.T) {
	dsn, _ := store.NewTestPostgresTarget(t)
	t.Setenv(config.DatabaseURLEnv, dsn)
	a := setupTestAppConfigured(t, true, Options{}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
		cfg.Frontends = map[string]config.Frontend{
			"plex": {Enabled: true, Settings: map[string]any{"discovery": false}},
		}
	})
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a.catalog.SetEpisodeOrderDefault(nil)
	a.catalog.SetEpisodeOrderBatchDefault(nil)
	source := &plexDVDCountSource{toggleTestPluginMetadataSource{
		id: core.MetadataTVDB, name: "Fixture TV source", mediaTypes: []core.MediaType{core.TypeShow}, orders: []string{core.OrderDVD},
	}}
	source.enabled.Store(true)
	a.catalog.MetadataSources().Register(source)

	const tmdbID = 71
	show := core.ShowKey(tmdbID)
	ids := core.IDs{TMDB: tmdbID, TVDB: 321}
	past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	items := []core.Title{{Key: show, Type: core.TypeShow, IDs: ids, Title: "Episode order fixture", Released: past, ChildCount: 2, LeafCount: 3}}
	for season := range 3 {
		items = append(items, core.Title{Key: core.SeasonKey(tmdbID, season), Type: core.TypeSeason, ShowKey: show,
			ShowIDs: ids, Season: season, ChildCount: 1, Title: "Season", Released: past})
	}
	for _, ep := range []struct {
		season, episode int
		tmdb            int64
		title           string
	}{
		{0, 1, 1000, "Special"}, {1, 1, 1001, "First"}, {1, 2, 1002, "Second"}, {2, 1, 1003, "Third"},
	} {
		items = append(items, core.Title{Key: core.EpisodeKey(tmdbID, ep.season, ep.episode), Type: core.TypeEpisode,
			IDs: core.IDs{TMDB: ep.tmdb}, ShowKey: show, ShowIDs: ids, Season: ep.season, Episode: ep.episode, Title: ep.title, Released: past})
	}
	if err := a.catalog.UpsertDetailedTitles(ctx, items); err != nil {
		t.Fatal(err)
	}
	order := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}
	if err := a.catalog.SetEpisodeOrder(ctx, show, order); err != nil {
		t.Fatal(err)
	}
	layout, err := a.catalog.HydrateEpisodeLayout(ctx, show)
	if err != nil {
		t.Fatal(err)
	}
	bonus, ok := layout.EpisodeAt(1, 2)
	if !ok || !bonus.Key.Allocated() || !layout.Seasons[1].Allocated() {
		t.Fatalf("DVD fixture must contain a shadow season and episode: %+v", layout)
	}
	for _, key := range []core.RatingKey{core.EpisodeKey(tmdbID, 0, 1), core.EpisodeKey(tmdbID, 1, 1), bonus.Key} {
		if err := a.state.Scrobble(ctx, owner.ID, key); err != nil {
			t.Fatal(err)
		}
	}
	inst, ok := a.frontends.registry.Instance("plex")
	if !ok {
		inst, err = a.frontends.registry.Mount(ctx, "plex")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = a.frontends.registry.Unmount(context.Background(), "plex") })
	}
	assertCounts := func(path string, children, leaves, viewed int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-Plex-Token", "test-owner")
		out := httptest.NewRecorder()
		inst.Handler().ServeHTTP(out, req)
		if out.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, out.Code, out.Body)
		}
		var payload struct {
			MediaContainer struct {
				Metadata []struct {
					RatingKey                              string
					ChildCount, LeafCount, ViewedLeafCount *int
				}
			}
		}
		if err := json.Unmarshal(out.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		for _, item := range payload.MediaContainer.Metadata {
			if item.RatingKey != show.String() {
				continue
			}
			if item.ChildCount == nil || *item.ChildCount != children || item.LeafCount == nil || *item.LeafCount != leaves ||
				item.ViewedLeafCount == nil || *item.ViewedLeafCount != viewed {
				t.Fatalf("%s: want child/leaf/viewed %d/%d/%d, body %s", path, children, leaves, viewed, out.Body)
			}
			return
		}
		t.Fatalf("%s: fixture show missing: %s", path, out.Body)
	}
	const section = "/library/sections/2/all?type=2"
	assertCounts(section, 1, 2, 2)
	assertCounts("/library/metadata/"+show.String(), 1, 2, 2)
	if err := a.catalog.SetEpisodeOrder(ctx, show, core.EpisodeOrder{}); err != nil {
		t.Fatal(err)
	}
	var cached int
	if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_order_episodes WHERE show_key=?`, show).Scan(&cached); err != nil || cached != 3 {
		t.Fatalf("clearing should retain the three DVD coordinates: count=%d error=%v", cached, err)
	}
	canonical, err := a.catalog.CachedGetMany(ctx, []core.RatingKey{show})
	if err != nil || canonical[show].ChildCount != 2 || canonical[show].LeafCount != 3 {
		t.Fatalf("cleared catalogue counts: %+v, %v", canonical[show], err)
	}
	assertCounts(section, 2, 3, 1)
}
