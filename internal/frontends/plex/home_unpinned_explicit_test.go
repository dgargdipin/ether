package plex

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/personalize"
)

func TestExplicitUnpinnedPerLibraryHomeRowSurvivesPinFilter(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	defer f.srv.Close()
	engine, err := personalize.New(personalize.Options{
		DB: discoveryDB(t), Catalog: recommendationsCatalog{f.catalog}, State: f.srv.state(),
		RefreshEvery: -1, FlushEvery: time.Hour, MinRowItems: -1, Now: func() time.Time { return fixedNow },
		PageLibraries: func(context.Context) []core.PageLibrary {
			return []core.PageLibrary{
				{ID: 1, Name: "Movies", MediaType: core.TypeMovie, Caps: []string{core.CapCatalogue, core.CapCharts}},
				{ID: 2, Name: "TV Shows", MediaType: core.TypeShow, Caps: []string{core.CapCatalogue, core.CapCharts}},
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	f.srv.setRecommender(engine)
	if err := engine.Rebuild(ctx, &ownerUser); err != nil {
		t.Fatal(err)
	}

	explicitMovies := core.Row{
		Name:      "Picked {library}",
		Source:    core.RowSource{Kind: personalize.KindTrending, Params: map[string]string{"window": "day"}},
		Scope:     core.RowScope{Libraries: []core.LibraryID{1}, PerLibrary: true},
		Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1},
	}
	unscopedPerLib := core.Row{
		Source:    core.RowSource{Kind: personalize.KindTrending, Params: map[string]string{"window": "day"}},
		Scope:     core.RowScope{PerLibrary: true},
		Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2},
	}
	if _, err := engine.SavePage(ctx, core.RowPage{
		Key:  core.PageHome,
		Rows: []core.Row{explicitMovies, unscopedPerLib},
	}); err != nil {
		t.Fatal(err)
	}

	readHubs := func(path string, client ...string) []model.Hub {
		t.Helper()
		headers := append([]string{"Accept", "application/json"}, client...)
		rec := f.get(t, path, headers...)
		var body struct{ MediaContainer model.MediaContainer }
		if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != 200 || err != nil {
			t.Fatalf("%s: status %d, decode %v: %s", path, rec.Code, err, rec.Body.String())
		}
		return body.MediaContainer.Hub
	}

	for _, tc := range []struct {
		name    string
		path    string
		headers []string
		want    []string
	}{
		{
			name:    "Plex Web no pins keeps explicit unpinned library",
			path:    "/hubs/promoted?contentDirectoryID=&pinnedContentDirectoryID=&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome"},
			want:    []string{"Picked Movies"},
		},
		{
			name:    "iOS no pins keeps explicit unpinned library",
			path:    "/hubs?contentDirectoryID=&pinnedContentDirectoryID=&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex for iOS", "X-Plex-Platform", "iOS"},
			want:    []string{"Picked Movies"},
		},
		{
			name:    "Android TV one pin keeps explicit unpinned library and pinned unscoped row",
			path:    "/hubs/promoted?contentDirectoryID=2&pinnedContentDirectoryID=2&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android"},
			want:    []string{"Picked Movies", "Trending TV Shows"},
		},
		{
			name:    "Plex Web all pins keeps explicit and unscoped rows",
			path:    "/hubs/promoted?contentDirectoryID=1,2&pinnedContentDirectoryID=1,2&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome"},
			want:    []string{"Picked Movies", "Trending Movies", "Trending TV Shows"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hubs := readHubs(tc.path, tc.headers...)
			var titles []string
			for _, h := range hubs {
				titles = append(titles, h.Title)
			}
			if !slices.Equal(titles, tc.want) {
				t.Fatalf("titles = %q, want %q", titles, tc.want)
			}
			if len(hubs[0].Metadata) != 1 || hubs[0].Metadata[0].RatingKey != fightClub.Key.String() {
				t.Fatalf("explicit unpinned row items = %+v, want [%s]", hubs[0].Metadata, fightClub.Key)
			}
		})
	}
}
