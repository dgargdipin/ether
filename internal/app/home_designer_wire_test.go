package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

func TestHomeDesignerWire(t *testing.T) {
	a := setupTestAppOwner(t)
	ctx := t.Context()
	const ownerToken = "test-owner"
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	audience := core.Audience{Mode: core.AudienceEveryone}
	names := []string{"Continue Watching", "Trending Today", "Top 250 Movies", "Critically Acclaimed", "Popular"}
	rows := []core.Row{{Name: names[0], Source: core.RowSource{Kind: personalize.KindContinue}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1, Audience: audience}}}
	for n, name := range names {
		var keys []string
		for j := 1; j <= 4; j++ {
			key := core.MovieKey(int64(100*n + j))
			title := core.Title{Key: key, IDs: core.IDs{TMDB: int64(100*n + j)}, Type: core.TypeMovie, Title: fmt.Sprintf("%s item %d", name, j), Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), Runtime: 90 * time.Minute, VoteCount: 6000, Rating: 8, PosterPath: "/poster.jpg", BackdropPath: "/backdrop.jpg"}
			if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, key.String())
		}
		if n == 0 {
			if err := a.state.Progress(ctx, owner.ID, core.MovieKey(1), 20*time.Minute, 90*time.Minute, "stopped"); err != nil {
				t.Fatal(err)
			}
			continue
		}
		spec, err := a.collections.CreateSpec(ctx, core.CollectionSpec{Name: name, MediaType: "movie", Sources: []core.CollectionSource{{Kind: "titles", Keys: keys}}, BrowseInApps: true})
		if err != nil {
			t.Fatal(err)
		}
		if n < 4 {
			rows = append(rows, core.Row{Name: name, Source: core.RowSource{Kind: personalize.SourceCollection, Params: map[string]string{"collection": spec.ID}}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: n + 1, Audience: audience}})
		}
	}
	if err := a.personalize.Rebuild(ctx, owner); err != nil {
		t.Fatal(err)
	}
	const device = "designer-wire"
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	type readJSON func(*testing.T, string, any)
	clients := map[core.Protocol]readJSON{}
	for _, protocol := range []core.Protocol{"plex", "jellyfin", "emby", "vela", "silo"} {
		inst, ok := a.frontends.registry.Instance(protocol)
		if !ok {
			inst, err = a.frontends.registry.Mount(ctx, protocol)
			if err != nil {
				t.Fatal(err)
			}
		}
		token := ownerToken
		if protocol != "plex" {
			token, err = grants.Issue(ctx, owner.ID, nil, string(protocol), core.Device{ID: device})
			if err != nil {
				t.Fatal(err)
			}
		}
		clients[protocol] = func(t *testing.T, path string, out any) {
			t.Helper()
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.Header.Set("Accept", "application/json")
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("X-Vela-Device-Id", device)
			r.Header.Set("X-Silo-Device-Id", device)
			r.Header.Set("X-Plex-Token", token)
			r.Header.Set("X-Plex-Client-Identifier", device)
			r.Header.Set("X-Plex-Product", "Plex for iOS")
			r.Header.Set("X-Plex-Platform", "iOS")
			r.Header.Set("X-Emby-Authorization", fmt.Sprintf(`MediaBrowser Token="%s", Client="Infuse-Direct", Device="AppleTV", DeviceId="%s", Version="8.5.9"`, token, device))
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, r)
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), out) != nil {
				t.Fatalf("%s %s: %d %s", protocol, path, w.Code, w.Body)
			}
		}
	}
	// Keep library membership deterministic while testing the distinct Home page.
	if _, err := a.personalize.SavePage(ctx, core.RowPage{
		Key:  core.LibraryPage(core.LibraryMovies, "recommended"),
		Rows: []core.Row{rows[0]},
	}); err != nil {
		t.Fatal(err)
	}
	var revision int64
	for _, manual := range []bool{false, true} {
		pageRows := slices.Clone(rows)
		want := names[:4]
		pageRows[3].Placement.Mode, pageRows[3].Placement.Position = core.PlacementAuto, 0
		if manual {
			pageRows = []core.Row{rows[2], rows[0], rows[1]}
			want = []string{names[2], names[0], names[1]}
			for i := range pageRows {
				pageRows[i].Placement.Mode = core.PlacementPinned
				pageRows[i].Placement.Position = i + 1
			}
		}
		saved, err := a.personalize.SavePage(ctx, core.RowPage{Key: core.PageHome, Revision: revision, Rows: pageRows})
		if err != nil {
			t.Fatal(err)
		}
		revision = saved.Revision
		t.Run(fmt.Sprintf("all_pinned=%t", manual), func(t *testing.T) {
			check := func(surface string, got, expected []string) {
				t.Helper()
				t.Logf("%s = %v", surface, got)
				if !slices.Equal(got, expected) {
					t.Errorf("%s = %v, want %v", surface, got, expected)
				}
			}
			var sectionRows []string
			for _, path := range []string{"/hubs", "/hubs?excludeContinueWatching=1", "/hubs/sections/1", "/hubs/sections/1?excludeContinueWatching=1", "/hubs?contentDirectoryID=1", "/hubs?contentDirectoryID=1&excludeContinueWatching=1"} {
				var result struct {
					MediaContainer struct {
						Hub []struct{ Title, HubIdentifier string }
					}
				}
				clients["plex"](t, path, &result)
				var got []string
				for _, row := range result.MediaContainer.Hub {
					got = append(got, row.Title)
				}
				if strings.HasPrefix(path, "/hubs/sections/") {
					if strings.Contains(path, "excludeContinueWatching") {
						expected := slices.DeleteFunc(slices.Clone(sectionRows), func(name string) bool { return name == names[0] })
						check("plex "+path+" (library Recommended)", got, expected)
					} else {
						t.Logf("plex %s = %v (library Recommended)", path, got)
						sectionRows = got
						if !slices.Contains(sectionRows, names[0]) || slices.Contains(sectionRows, "Popular") {
							t.Errorf("unexpected library Recommended rows: %v", sectionRows)
						}
					}
					continue
				}
				expected := slices.Clone(want)
				if manual && !strings.Contains(path, "contentDirectoryID") {
					// A moved Designer row is served as a regular Home shelf,
					// even when the client requests its native progress separately.
					if hubs := result.MediaContainer.Hub; len(hubs) < 2 || hubs[1].HubIdentifier != "home.ether.started" {
						t.Errorf("%s did not project the moved Continue Watching row: %+v", path, hubs)
					}
				} else if strings.Contains(path, "excludeContinueWatching") {
					expected = slices.DeleteFunc(expected, func(name string) bool { return name == names[0] })
				}
				check("plex "+path, got, expected)
			}
			var bootstrap struct {
				Rows []struct {
					Name  string
					Items []json.RawMessage
				}
			}
			clients["vela"](t, "/vela/v0/bootstrap", &bootstrap)
			var velaNames []string
			for _, row := range bootstrap.Rows {
				if len(row.Items) == 0 {
					t.Errorf("Vela row %q has no cards", row.Name)
				}
				velaNames = append(velaNames, row.Name)
			}
			check("vela bootstrap", velaNames, want)
			for _, path := range []string{"/api/v2/home/layout", "/api/v2/home/sections"} {
				var layout struct{ Sections []struct{ Title string } }
				clients["silo"](t, path, &layout)
				var siloNames []string
				for _, row := range layout.Sections {
					siloNames = append(siloNames, row.Title)
				}
				check("silo "+path, siloNames, want)
			}

			type item struct{ Name, ID string }
			userID, err := ids.GUID(ids.User, owner.ID)
			if err != nil {
				t.Fatal(err)
			}
			const fields = "&fields=DateCreated%2CEtag%2CGenres%2CMediaSources%2CAlternateMediaSources%2COverview%2CParentId%2CPath%2CProviderIds%2CSortName%2CRecursiveItemCount%2CChildCount"
			for _, protocol := range []core.Protocol{"jellyfin", "emby"} {
				read := clients[protocol]
				viewsPath := "/UserViews?includeExternalContent=false&userId=" + userID
				if protocol == "emby" {
					viewsPath = "/Users/" + userID + "/Views"
				}
				var views struct{ Items []item }
				read(t, viewsPath, &views)
				var served, folders []string
				namesByID := make(map[string]string, len(views.Items))
				for _, view := range views.Items {
					namesByID[view.ID] = view.Name
					folders = append(folders, view.Name)
					var latest []item
					read(t, "/Items/Latest?limit=20&startIndex=0&userId="+userID+"&parentId="+view.ID+fields, &latest)
					if len(latest) > 0 {
						served = append(served, view.Name)
						if slices.Contains(want, view.Name) && latest[0].Name != view.Name+" item 1" {
							t.Errorf("%s Latest for %s starts with %q", protocol, view.Name, latest[0].Name)
						}
					}
				}
				t.Logf("%s UserViews = %v", protocol, folders)
				// Continue Watching is the native Resume section, not a folder.
				shelves := slices.DeleteFunc(slices.Clone(want), func(name string) bool { return name == "Continue Watching" })
				check(string(protocol)+" Latest shelves", served, shelves)
				if protocol == "emby" {
					var sections struct {
						Items []struct{ SectionType, CollectionID string }
					}
					read(t, "/Users/"+userID+"/HomeSections", &sections)
					var got []string
					for _, section := range sections.Items {
						switch section.SectionType {
						case "SmallLibraryTiles":
						case "Resume":
							got = append(got, "Continue Watching")
						default:
							got = append(got, namesByID[section.CollectionID])
						}
					}
					check("emby HomeSections", got, want)
				}
				for _, path := range []string{"/UserItems/Resume?limit=40&mediaTypes=Video&recursive=true&userId=", "/Shows/NextUp?limit=20&startIndex=0&userId="} {
					var activity struct{ Items []item }
					read(t, path+userID+fields, &activity)
					var activityNames []string
					for _, item := range activity.Items {
						activityNames = append(activityNames, item.Name)
					}
					var expected []string
					if strings.Contains(path, "/Resume") {
						expected = []string{names[0] + " item 1"}
					}
					check(string(protocol)+" "+strings.Split(path, "?")[0], activityNames, expected)
				}
			}
		})
	}

	t.Run("watchlist per library", func(t *testing.T) {
		released := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		show := core.Title{Key: core.ShowKey(800), IDs: core.IDs{TMDB: 800}, Type: core.TypeShow, Title: "Saved show", Year: 2000,
			Released: released, LastAirDate: released.AddDate(0, 0, 63), LeafCount: 10, PosterPath: "/poster.jpg"}
		if err := a.catalog.UpsertTitle(ctx, show, true); err != nil {
			t.Fatal(err)
		}
		if err := a.watchlist.SaveSettings(ctx, watchlist.Settings{Enabled: true, CheckHours: 6}); err != nil {
			t.Fatal(err)
		}
		for _, key := range []core.RatingKey{core.MovieKey(1), show.Key} {
			if err := a.watchlist.Remind(core.WithLocalResponse(ctx), owner, key); err != nil {
				t.Fatalf("save %s on watchlist: %v", key, err)
			}
		}
		row := core.Row{Name: "Saved {library}", Source: core.RowSource{Kind: personalize.KindWatchlist},
			Scope:     core.RowScope{PerLibrary: true, Libraries: []core.LibraryID{core.LibraryShows, core.LibraryMovies}},
			Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: audience}}
		if _, err := a.personalize.SavePage(ctx, core.RowPage{Key: core.PageHome, Revision: revision, Rows: []core.Row{row}, ListOrder: true}); err != nil {
			t.Fatal(err)
		}
		want := []string{"Saved TV Shows", "Saved Movies"}
		var plex struct {
			MediaContainer struct{ Hub []struct{ Title string } }
		}
		clients["plex"](t, "/hubs", &plex)
		var vela struct{ Rows []struct{ Name string } }
		clients["vela"](t, "/vela/v0/bootstrap", &vela)
		var plexNames, velaNames []string
		for _, hub := range plex.MediaContainer.Hub {
			plexNames = append(plexNames, hub.Title)
		}
		for _, row := range vela.Rows {
			velaNames = append(velaNames, row.Name)
		}
		for protocol, titles := range map[string][]string{"plex": plexNames, "vela": velaNames} {
			if !slices.Equal(titles, want) {
				t.Errorf("%s watchlist shelves = %v, want %v", protocol, titles, want)
			}
		}
		userID, err := ids.GUID(ids.User, owner.ID)
		if err != nil {
			t.Fatal(err)
		}
		for protocol, path := range map[core.Protocol]string{
			"jellyfin": "/UserViews?includeExternalContent=false&userId=" + userID,
			"emby":     "/Users/" + userID + "/Views",
		} {
			var views struct{ Items []struct{ Name string } }
			clients[protocol](t, path, &views)
			var saved []string
			for _, view := range views.Items {
				if strings.HasPrefix(view.Name, "Saved ") {
					saved = append(saved, view.Name)
				}
			}
			if !slices.Equal(saved, want) {
				t.Errorf("%s watchlist views = %v, want %v", protocol, saved, want)
			}
		}
	})

}
