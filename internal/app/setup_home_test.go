package app

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestFinishSetupSeedsCuratedHomeOnce(t *testing.T) {
	a := newHomeSetupFixture(t)
	ctx := t.Context()
	if _, exists := a.personalize.Page(ctx, core.PageHome); exists {
		t.Fatal("new install unexpectedly has a saved Home layout")
	}
	finishHomeSetup(t, a)
	page, exists := a.personalize.Page(ctx, core.PageHome)
	if !exists || page.Revision != 1 {
		t.Fatalf("setup did not save an initial layout: exists=%t revision=%d", exists, page.Revision)
	}
	var names []string
	recent := 0
	for _, row := range page.Rows {
		switch row.Source.Kind {
		case "collection":
			spec, err := a.collections.GetSpec(ctx, row.Source.Param("collection", ""))
			if err != nil {
				t.Fatal(err)
			}
			if !row.Look.HideWatched || row.Placement.Audience.Mode != core.AudienceEveryone {
				t.Errorf("%s has the wrong first-run placement: %+v", spec.Name, row)
			}
			names = append(names, spec.Name)
		case personalize.KindRecentlyAdded:
			recent++
		case personalize.KindPickedByEther, personalize.KindTrending, personalize.KindPopular,
			personalize.KindNewReleases, personalize.KindNewThisWeek, personalize.KindTop10, personalize.KindTop10Today:
			t.Errorf("overlapping default remains on Home: %s", row.Source.Kind)
		}
	}
	want := []string{"Trending Movies", "Trending Shows", "Popular Movies", "Popular Shows", "New Movies", "New Shows"}
	if !slices.Equal(names, want) || recent != 1 {
		t.Fatalf("Home rows = %v and %d Recently Added; want %v and one Recently Added", names, recent, want)
	}
	specs, err := a.collections.ListSpecsLight(ctx)
	if err != nil {
		t.Fatal(err)
	}
	curated := 0
	for _, spec := range specs {
		if strings.HasPrefix(spec.TemplateID, "home-") {
			curated++
		}
	}
	if curated != len(want) {
		t.Fatalf("fresh setup created %d curated collections, want %d", curated, len(want))
	}
	finishHomeSetup(t, a)
	after, _ := a.personalize.Page(ctx, core.PageHome)
	if !reflect.DeepEqual(page, after) {
		t.Fatal("finishing setup again changed the saved Home")
	}
}

func TestFinishSetupKeepsAnExistingHome(t *testing.T) {
	a := newHomeSetupFixture(t)
	ctx := t.Context()
	before, err := a.personalize.SavePage(ctx, core.RowPage{
		Key: core.PageHome, ListOrder: true, Rows: []core.Row{{
			Name: "What I watch", Source: core.RowSource{Kind: personalize.KindContinue},
			Placement: core.RowPlacement{Mode: core.PlacementAuto},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	finishHomeSetup(t, a)
	after, _ := a.personalize.Page(ctx, core.PageHome)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("setup changed the owner's Home: before=%+v after=%+v", before, after)
	}
}

func newHomeSetupFixture(t *testing.T) *App {
	t.Helper()
	dsn, _ := store.NewTestPostgresTarget(t)
	t.Setenv(config.DatabaseURLEnv, dsn)
	cacheDir := t.TempDir()
	a := setupTestAppConfigured(t, false, Options{}, func(cfg *config.Config) {
		cfg.Plex.Claimed = true
		cfg.Catalog.TMDBDisabled = true
		cfg.Cache.Dir = cacheDir
	})
	if err := a.users.SetOwner(t.Context(), plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	return a
}

func finishHomeSetup(t *testing.T, a *App) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://localhost/ether/api/setup/complete",
		strings.NewReader(`{"skippedSteps":["sources","indexers"]}`)).WithContext(t.Context())
	req.RemoteAddr = "127.0.0.1:1000"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Plex-Token", "test-owner")
	req.Header.Set("X-Ether-Request", "1")
	out := httptest.NewRecorder()
	a.Handler().ServeHTTP(out, req)
	if out.Code != http.StatusOK || !a.cfg.Read().SetupComplete {
		t.Fatalf("finish setup: HTTP %d %s", out.Code, out.Body)
	}
}
