package app

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestVelaHomeQualityRowRefillsFromPublishedMembers(t *testing.T) {
	dsn, pg := store.NewTestPostgresTarget(t)
	t.Setenv(config.DatabaseURLEnv, dsn)
	a := setupTestAppConfigured(t, true, Options{}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
	})
	if dialect := store.DialectOf(a.db); (dialect == store.Postgres) != pg {
		t.Fatalf("unexpected fixture database dialect %s", dialect)
	}
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var keys []core.RatingKey
	var sourceKeys []string
	var titles []core.Title
	for id := int64(1); id <= 60; id++ {
		key := core.MovieKey(id)
		titles = append(titles, core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: id},
			Title: fmt.Sprintf("Fixture film %02d", id), Year: 2000,
			Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), PosterPath: "/poster.jpg"})
		keys, sourceKeys = append(keys, key), append(sourceKeys, key.String())
	}
	if err := a.catalog.UpsertDetailedTitles(ctx, titles); err != nil {
		t.Fatal(err)
	}
	collection, err := a.collections.CreateSpec(ctx, core.CollectionSpec{
		Name: "Fixture films", TemplateID: "home-trending-films", MediaType: "movie",
		Sources: []core.CollectionSource{{Kind: "titles", Keys: sourceKeys}},
		Sort:    "source", Limit: len(keys),
	})
	if err != nil {
		t.Fatal(err)
	}
	page := core.RowPage{Key: core.PageHome, ListOrder: true, Rows: []core.Row{{
		ID: "rmyfilms1", Source: core.RowSource{Kind: "collection", Params: map[string]string{"collection": collection.ID}},
		Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1, Audience: core.Audience{Mode: core.AudienceEveryone}},
		Look:      core.RowLook{HideWatched: true},
	}}}
	page, err = a.personalize.SavePage(ctx, page)
	if err != nil {
		t.Fatal(err)
	}
	exp, err := a.newSurfaceExperience("vela")
	if err != nil {
		t.Fatal(err)
	}
	read := func() []core.RatingKey {
		t.Helper()
		rows, err := exp.Rows(ctx, frontend.RowRequest{
			Viewer: viewer, Device: core.Device{ID: "home-quality", Product: "Vela", Platform: "Web"},
			Placement: frontend.PlacementHome, Limit: 24,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.Title != collection.Name {
				continue
			}
			var out []core.RatingKey
			for _, entry := range row.Entries {
				if entry.Title != nil {
					out = append(out, entry.Title.Key)
				}
			}
			return out
		}
		return nil
	}
	if got := read(); !slices.Equal(got, keys[:24]) {
		t.Fatalf("initial shelf = %v, want %v", got, keys[:24])
	}
	for _, key := range keys[:28] {
		if err := a.state.Scrobble(ctx, viewer.ID, key); err != nil {
			t.Fatal(err)
		}
	}
	if got := read(); !slices.Equal(got, keys[28:52]) {
		t.Fatalf("refilled shelf = %v, want %v", got, keys[28:52])
	}
	page.Rows[0].Look.HideWatched = false
	if _, err := a.personalize.SavePage(ctx, page); err != nil {
		t.Fatal(err)
	}
	if got := read(); !slices.Equal(got, keys[:24]) {
		t.Fatalf("ordinary shelf = %v, want %v", got, keys[:24])
	}
}
