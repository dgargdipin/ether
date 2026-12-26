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

// The saved Home page and Continue Watching reach the Plex apps that show the
// saved page whichever libraries the viewer pinned.
func TestHomeDoesNotRequirePins(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	defer f.srv.Close()
	f.state.set(ownerUser.ID, ws(fightClub.Key, 60_000, 0))
	f.state.set(ownerUser.ID, ws(bbE1.Key, 60_000, 0))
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
	trending := core.RowSource{Kind: personalize.KindTrending, Params: map[string]string{"window": "day"}}
	if _, err := engine.SavePage(ctx, core.RowPage{Key: core.PageHome, Rows: []core.Row{
		{Source: core.RowSource{Kind: personalize.KindContinue}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1}},
		{Name: "Trending Today", Source: trending, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2}},
		{Name: "Picked {library}", Source: trending, Scope: core.RowScope{Libraries: []core.LibraryID{1}, PerLibrary: true}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 3}},
	}}); err != nil {
		t.Fatal(err)
	}
	read := func(t *testing.T, product, path string) []model.Hub {
		t.Helper()
		rec := f.get(t, path, "Accept", "application/json", "X-Plex-Product", product)
		var body struct{ MediaContainer model.MediaContainer }
		if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != 200 || err != nil {
			t.Fatalf("%s: status %d, decode %v", path, rec.Code, err)
		}
		return body.MediaContainer.Hub
	}
	keys := func(items []model.Metadata) []string {
		var out []string
		for _, item := range items {
			out = append(out, item.RatingKey)
		}
		slices.Sort(out)
		return out
	}
	resume := []string{fightClub.Key.String(), bbE1.Key.String()}
	slices.Sort(resume)
	pageOnly := func(product, path string) {
		t.Helper()
		for _, hub := range read(t, product, path) {
			for _, item := range hub.Metadata {
				if item.Type == "movie" {
					t.Errorf("%s: library page %s shows %q from another library", product, path, item.Title)
				}
			}
		}
	}
	mixed := []string{fightClub.Key.String(), breakingBad.Key.String()}
	slices.Sort(mixed)

	for _, product := range []string{
		"Plex Web", "Plex Desktop", "Plex for iOS", "Plex for Android (Mobile)", "Plex for Apple TV",
		"Plex for Android (TV)", "Plex for Fire TV",
	} {
		t.Run(product, func(t *testing.T) {
			pageOnly(product, "/hubs/sections/2?count=12")
			// One pin, as Plex Web sends it. In the other apps the same request
			// may be a library's own page, which shows that library only.
			want := []string{bbE1.Key.String()}
			if product == "Plex Web" || product == "Plex Desktop" {
				want = resume
			}
			deck := read(t, product, "/hubs/continueWatching?contentDirectoryID=2&includeMeta=1&excludeFields=summary")
			if len(deck) != 1 || !slices.Equal(keys(deck[0].Metadata), want) {
				t.Errorf("one directory: Continue Watching = %+v, want %v", deck, want)
			}
			// Library 2 is the only library pinned here; "2,playlists" and
			// "2,99" are the list forms apps send without the pin list.
			for _, query := range []string{
				"contentDirectoryID=&pinnedContentDirectoryID=", "contentDirectoryID=", "pinnedContentDirectoryID=",
				"contentDirectoryID=2&pinnedContentDirectoryID=2", "contentDirectoryID=2,playlists&pinnedContentDirectoryID=2,playlists",
				"contentDirectoryID=2,playlists", "contentDirectoryID=2,99", "",
			} {
				hubs := read(t, product, "/hubs/promoted?excludeContinueWatching=1&count=12&"+query)
				var titles []string
				for _, hub := range hubs {
					titles = append(titles, hub.Title)
				}
				if !slices.Equal(titles, []string{"Trending Today", "Picked Movies"}) {
					t.Errorf("promoted %q = %q", query, titles)
				} else if got := keys(hubs[0].Metadata); !slices.Equal(got, mixed) {
					t.Errorf("promoted %q Trending = %v, want %v", query, got, mixed)
				}
				deck := read(t, product, "/hubs/continueWatching?"+query)
				if len(deck) != 1 || !slices.Equal(keys(deck[0].Metadata), resume) {
					t.Errorf("Continue Watching %q = %+v, want %v", query, len(deck), resume)
				}
				if query == "" {
					continue
				}
				rec := f.get(t, "/hubs/continueWatching/items?"+query, "Accept", "application/json", "X-Plex-Product", product)
				var body struct{ MediaContainer model.MediaContainer }
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || !slices.Equal(keys(body.MediaContainer.Metadata), resume) {
					t.Errorf("Continue Watching items %q = %d %v", query, rec.Code, keys(body.MediaContainer.Metadata))
				}
			}
		})
	}
}
