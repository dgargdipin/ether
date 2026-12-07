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
	readWith := func(path string, client ...string) []string {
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
		var titles []string
		for _, h := range body.MediaContainer.Hub {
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
	home := "/hubs/promoted?contentDirectoryID=1,2&pinnedContentDirectoryID=1,2&includeMeta=1&count=12"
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
	shows := row(personalize.KindTrending, "Trending Shows Today (English)", 3, 2)
	page, err := engine.SavePage(ctx, core.RowPage{Key: core.PageHome,
		Length: core.PageLength{Rows: 3}, Rows: []core.Row{row(personalize.KindContinue, "", 1, 0), movies, shows}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Continue Watching", "Trending Today", "Trending Shows Today (English)"}
	if slices.Equal(before, want) {
		t.Fatalf("warm response already had saved layout: %v", before)
	}
	preview, err := engine.PreviewPage(ctx, &friendUser, core.PageHome, core.PagePreviewRequest{Device: core.DeviceWeb, At: fixedNow, Count: 12})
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
		{"iOS", []string{"X-Plex-Product", "Plex for iOS", "X-Plex-Platform", "iOS", "X-Plex-Device", "iPhone"}},
		{"Apple TV", []string{"X-Plex-Product", "Plex for Apple TV", "X-Plex-Platform", "tvOS"}},
		{"Android", []string{"X-Plex-Product", "Plex for Android", "X-Plex-Platform", "Android"}},
		{"Android TV", []string{"X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android", "X-Plex-Device", "SHIELD Android TV"}},
		{"Roku", []string{"X-Plex-Product", "Plex for Roku", "X-Plex-Platform", "Roku"}},
		{"Samsung", []string{"X-Plex-Product", "Plex for Samsung", "X-Plex-Platform", "Tizen"}},
		{"LG", []string{"X-Plex-Product", "Plex for LG", "X-Plex-Platform", "webOS"}},
		{"Kodi", []string{"X-Plex-Product", "PM4K", "X-Plex-Device", "Kodi"}},
	} {
		t.Run(client.name, func(t *testing.T) {
			if got := readWith(home, client.headers...); !slices.Equal(got, want) {
				t.Errorf("rows %q, want console preview order %q", got, want)
			}
		})
	}
	check("/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1,2&includeMeta=1&count=12&excludeContinueWatching=1", want[1])
	check("/hubs/promoted?contentDirectoryID=2&pinnedContentDirectoryID=1,2&includeMeta=1&count=12&excludeContinueWatching=1", want[2])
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
		saveCuratedPage(t, engine, core.LibraryPage(tc.lib, "recommended"), 0,
			row(personalize.KindTrending, tc.title, 0, 0), row(personalize.KindRecentlyAdded, "", 0, 0))
		recommended := []string{tc.title, "Recently Added in " + libTitle}
		check("/hubs/sections/"+tc.id+"?includeMeta=1&count=12", recommended...)
		check("/hubs/promoted?contentDirectoryID="+tc.id+"&includeMeta=1&count=12", recommended...)
	}

	// An open Personalized page can still add its picks. Its pinned library
	// scope must not introduce a native Recently Added shelf.
	page.Length.Rows = 20
	page, err = engine.SavePage(ctx, page)
	if err != nil {
		t.Fatal(err)
	}
	check(home, read("/hubs/promoted?includeMeta=1&count=12")...)

	// The exact same URLs immediately reflect a subsequent Everyone save.

	if _, err := engine.SavePage(ctx, page); err != nil {
		t.Fatal(err)
	}
	check(home, want...)
}
