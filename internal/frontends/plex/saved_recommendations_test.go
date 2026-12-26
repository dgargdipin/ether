package plex

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/personalize"
)

type recommendationsCatalog struct{ *fakeCatalog }

func (c recommendationsCatalog) List(_ context.Context, name string, typ core.MediaType, _ int) ([]core.Title, error) {
	switch {
	case name == "trending_day" && typ == core.TypeMovie:
		return []core.Title{fightClub}, nil
	case name == "trending_day" && typ == core.TypeShow:
		return []core.Title{breakingBad}, nil
	case name == "popular" && typ == core.TypeMovie:
		return []core.Title{alien}, nil
	case name == "popular" && typ == core.TypeShow, name == "airing_today" && typ == core.TypeShow:
		return []core.Title{breakingBad}, nil
	default:
		return nil, nil
	}
}

func TestPlexWebSharedViewerSavedRecommendations(t *testing.T) {
	ctx := context.Background()
	var engine *personalize.Engine
	f := newFixture(func(d *testServerDeps) {
		d.HomeCache = &testHomeCache{
			Revision: func(context.Context, *core.User) (frontend.HomeRevision, error) {
				return frontend.HomeRevision{Viewer: "shared"}, nil
			},
			Layout: func() uint64 { return engine.LayoutVersion() },
		}
	})
	defer f.srv.Close()
	f.state.set(friendUser.ID, core.WatchStatus{Key: fightClub.Key, ViewOffset: time.Minute, LastViewedAt: fixedNow})
	var err error
	engine, err = personalize.New(personalize.Options{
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
	if err := engine.Rebuild(ctx, &friendUser); err != nil {
		t.Fatal(err)
	}
	readHubs := func(path string, client ...string) []model.Hub {
		t.Helper()
		headers := []string{"Accept", "application/json", "X-Plex-Token", friendToken}
		if len(client) == 0 {
			client = []string{"X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome"}
		}
		rec := f.get(t, path, append(headers, client...)...)
		var body struct{ MediaContainer model.MediaContainer }
		if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != 200 || err != nil {
			t.Fatalf("%s: status %d, decode %v: %s", path, rec.Code, err, rec.Body.String())
		}
		return body.MediaContainer.Hub
	}
	readWith := func(path string, client ...string) []string {
		t.Helper()
		var titles []string
		for _, h := range readHubs(path, client...) {
			titles = append(titles, h.Title)
		}
		return titles
	}
	read := func(path string) []string { return readWith(path) }
	check := func(path string, want ...string) {
		t.Helper()
		if got := read(path); !slices.Equal(got, want) {
			t.Errorf("%s: rows %q, want %q", path, got, want)
		}
	}
	home := "/hubs/promoted?contentDirectoryID=1,2&pinnedContentDirectoryID=1,2&includeMeta=1&excludeFields=summary&count=12&includeExternalMetadata=1&includeRecentChannels=1"
	before := read(home)
	row := func(source, name string, position int, lib core.LibraryID) core.Row {
		r := core.Row{Source: core.RowSource{Kind: source}, Name: name, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: position}}
		if lib != 0 {
			r.Scope.Libraries = []core.LibraryID{lib}
		}
		if source == personalize.KindTrending {
			r.Source.Params = map[string]string{"window": "day"}
		}
		return r
	}
	movies := row(personalize.KindTrending, "Trending Today", 2, 1)
	// This fixture has one playable movie for both resume and trending.
	movies.Look.Style = core.RowStyleHero
	shows := row(personalize.KindTrending, "Trending Shows Today (English)", 3, 2)
	shows.Look.Card = "landscape"
	page, err := engine.SavePage(ctx, core.RowPage{Key: core.PageHome,
		Rows: []core.Row{row(personalize.KindContinue, "", 1, 0), movies, shows}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Continue Watching", "Trending Today", "Trending Shows Today (English)"}
	if slices.Equal(before, want) {
		t.Fatalf("warm response already had saved layout: %v", before)
	}
	preview, err := engine.PreviewPage(ctx, &friendUser, core.PageHome, core.PagePreviewRequest{At: fixedNow, Count: 12})
	if err != nil {
		t.Fatal(err)
	}
	var previewTitles []string
	for _, r := range preview.Rows {
		if !r.Hidden {
			previewTitles = append(previewTitles, r.Title)
		}
	}
	if !slices.Equal(previewTitles, want) {
		t.Fatalf("viewer preview rows %q, want %q", previewTitles, want)
	}
	check(home, want...)
	check("/hubs?includeMeta=1&count=12", want...)
	check("/hubs/promoted?includeMeta=1&count=12", want...)
	for _, client := range []struct {
		name    string
		headers []string
	}{
		{"Plex Web", []string{"X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome"}},
		{"desktop", []string{"X-Plex-Product", "Plex Desktop", "X-Plex-Platform", "Windows"}},
		{"Windows", []string{"X-Plex-Product", "Plex for Windows", "X-Plex-Platform", "Windows"}},
		{"Mac", []string{"X-Plex-Product", "Plex for Mac", "X-Plex-Platform", "macOS"}},
		{"iOS", []string{"X-Plex-Product", "Plex for iOS", "X-Plex-Platform", "iOS", "X-Plex-Device", "iPhone"}},
		{"Apple TV", []string{"X-Plex-Product", "Plex for Apple TV", "X-Plex-Platform", "tvOS"}},
		{"Android", []string{"X-Plex-Product", "Plex for Android (Mobile)", "X-Plex-Platform", "Android"}},
		{"Android TV", []string{"X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android", "X-Plex-Device", "SHIELD Android TV"}},
		{"Google TV", []string{"X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android", "X-Plex-Device", "Google TV"}},
		{"Fire TV", []string{"X-Plex-Product", "Plex for Android", "X-Plex-Platform", "Android", "X-Plex-Model", "AFTKRT"}},
		{"Fire TV app", []string{"X-Plex-Product", "Plex for Fire TV", "X-Plex-Platform", "Android"}},
		{"Amazon Fire TV", []string{"X-Plex-Product", "Plex for Amazon FireTV", "X-Plex-Platform", "Android", "X-Plex-Model", "karat", "X-Plex-Device", "AFTMA08C15"}},
		{"Plex iOS", []string{"X-Plex-Product", "Plex", "X-Plex-Platform", "iOS"}},
		{"Plex Android", []string{"X-Plex-Product", "Plex", "X-Plex-Platform", "Android"}},
		{"Roku", []string{"X-Plex-Product", "Plex for Roku", "X-Plex-Platform", "Roku"}},
		{"Samsung", []string{"X-Plex-Product", "Plex for Samsung", "X-Plex-Platform", "Tizen"}},
		{"LG", []string{"X-Plex-Product", "Plex for LG", "X-Plex-Platform", "webOS"}},
		{"Kodi", []string{"X-Plex-Product", "PM4K", "X-Plex-Device", "Kodi"}},
	} {
		t.Run(client.name, func(t *testing.T) {
			// Android TV and Fire TV assemble Home from the native Continue
			// Watching deck plus the promoted rows, so the deck carries the
			// row and promoted does not repeat it.
			nativeDeck := slices.Contains([]string{"Android TV", "Google TV", "Fire TV app", "Amazon Fire TV"}, client.name)
			wantHome := want
			if nativeDeck {
				wantHome = want[1:]
				if got := readWith("/hubs/continueWatching?contentDirectoryID=1,2&pinnedContentDirectoryID=1,2&includeMeta=1&count=12", client.headers...); !slices.Equal(got, want[:1]) {
					t.Fatalf("native Continue Watching deck rows %q, want %q", got, want[:1])
				}
			}
			if got := readWith(home, client.headers...); !slices.Equal(got, wantHome) {
				t.Fatalf("rows %q, want console preview order %q", got, wantHome)
			}
			checkStyles := func(hubs []model.Hub) {
				t.Helper()
				hero, wide := hubs[0], hubs[1]
				if hero.Style != "hero" || len(hero.Metadata) == 0 || hero.Metadata[0].Art == "" || hero.Metadata[0].Thumb == "" {
					t.Errorf("hero row lost its style or artwork: %+v", hero)
				}
				if wide.Style != "shelf" || len(wide.Metadata) == 0 || wide.Metadata[0].Art == "" || wide.Metadata[0].Thumb == "" {
					t.Errorf("landscape row lost its style or artwork: %+v", wide)
				}
				hasCoverArtHint := wide.Meta != nil && slices.ContainsFunc(wide.Meta.DisplayImage, func(img model.DisplayImage) bool {
					return img.Type == "show" && img.ImageType == "coverArt"
				})
				switch client.name {
				case "Apple TV":
					if wide.Metadata[0].Thumb != wide.Metadata[0].Art || imageURL(wide.Metadata[0], "coverArt") == "" {
						t.Errorf("Apple TV landscape row lost its wide artwork: %+v", wide)
					}
					if !hasCoverArtHint {
						t.Errorf("Apple TV did not receive the landscape display hint")
					}
				default:
					if hasCoverArtHint {
						t.Errorf("%s received a coverArt hint it cannot render", client.name)
					}
					if wide.Metadata[0].Thumb == wide.Metadata[0].Art || imageURL(wide.Metadata[0], "coverArt") != "" {
						t.Errorf("%s should keep portrait poster on Wide row, got thumb=%q art=%q coverArt=%q",
							client.name, wide.Metadata[0].Thumb, wide.Metadata[0].Art, imageURL(wide.Metadata[0], "coverArt"))
					}
				}
			}
			promoted := readHubs(home, client.headers...)
			if !nativeDeck {
				promoted = promoted[1:]
			}
			checkStyles(promoted)
			switch client.name {
			case "Plex Web", "Android TV", "Google TV", "Amazon Fire TV", "iOS", "Apple TV":
				for _, query := range []string{
					"?includeMeta=1&count=12",
					"?pinnedContentDirectoryID=&includeMeta=1&count=12",
					"?contentDirectoryID=&pinnedContentDirectoryID=&includeMeta=1&count=12",
				} {
					if got := readWith("/hubs/promoted"+query, client.headers...); !slices.Equal(got, wantHome) {
						t.Fatalf("Home without pins (%s): rows %q, want %q", query, got, wantHome)
					}
					if got := readWith("/hubs/continueWatching"+query, client.headers...); !slices.Equal(got, want[:1]) {
						t.Fatalf("Continue Watching without pins (%s): rows %q, want %q", query, got, want[:1])
					}
				}
			}

			switch client.name {
			case "iOS", "Apple TV", "Android", "Android TV", "Google TV", "Fire TV", "Fire TV app", "Plex iOS", "Plex Android":
				// The TV clients request one directory at a time. Reverse the
				// pins to prove the chosen source does not dictate row order.
				const opts = "&pinnedContentDirectoryID=2,1&includeMeta=1&excludeFields=summary&count=12&includeExternalMetadata=1&includeRecentChannels=1&excludeContinueWatching=1"
				first := "/hubs/promoted?contentDirectoryID=2" + opts
				second := "/hubs/promoted?contentDirectoryID=1" + opts
				if got := readWith(first, client.headers...); !slices.Equal(got, want[1:]) {
					t.Fatalf("pinned Home rows %q, want %q", got, want[1:])
				}
				if got := readWith(second, client.headers...); len(got) != 0 {
					t.Fatalf("secondary pinned directory repeated rows: %q", got)
				}
				checkStyles(readHubs(first, client.headers...))
			}
		})
	}
	// Plex Web's split requests carry shared Home rows on the first pin too.
	check("/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1,2&includeMeta=1&count=12&excludeContinueWatching=1", want[1:]...)
	check("/hubs/promoted?contentDirectoryID=2&pinnedContentDirectoryID=1,2&includeMeta=1&count=12&excludeContinueWatching=1")
	check("/hubs/promoted?contentDirectoryID=2,1&pinnedContentDirectoryID=2,1&includeMeta=1&count=12", want...)
	check("/hubs/continueWatching?contentDirectoryID=1,2&pinnedContentDirectoryID=1,2&includeMeta=1&count=12", "Continue Watching")

	// Library Recommended uses each library's saved page.
	for _, tc := range []struct {
		id, title string
		lib       core.LibraryID
	}{
		{"1", "Movies Recommended", 1},
		{"2", "TV Recommended", 2},
	} {
		libTitle := "Movies"
		if tc.lib == core.LibraryShows {
			libTitle = "TV Shows"
		}
		saveCuratedPage(t, engine, core.LibraryPage(tc.lib, "recommended"),
			row(personalize.KindTrending, tc.title, 0, 0), row(personalize.KindRecentlyAdded, "", 0, 0))
		recommended := []string{tc.title, "Recently Added in " + libTitle}
		check("/hubs/sections/"+tc.id+"?includeMeta=1&count=12", recommended...)
		check("/hubs/promoted?contentDirectoryID="+tc.id+"&includeMeta=1&count=12", recommended...)
	}

	// The exact same URLs immediately reflect a subsequent Everyone save.

	if _, err := engine.SavePage(ctx, page); err != nil {
		t.Fatal(err)
	}
	check(home, want...)
}
