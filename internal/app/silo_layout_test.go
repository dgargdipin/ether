package app

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/frontends/silo"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/identity"
)

func TestSiloRowVisibilityRoundTrip(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	admin := surfaceViewerAdmin{app: a, local: local}
	createViewer := func(name string) *core.User {
		t.Helper()
		account, err := admin.CreateLocalViewer(ctx, name, "fixture-password")
		if err != nil {
			t.Fatal(err)
		}
		return &account.User
	}
	viewer, other := createViewer("viewer"), createViewer("other")
	for _, user := range []*core.User{viewer, other} {
		if err := a.personalize.Rebuild(ctx, user); err != nil {
			t.Fatal(err)
		}
	}
	// The automatic Recently Added shelf needs at least three titles with
	// enough votes to pass feed curation before visibility can be tested.
	titles := []core.Title{
		{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "First movie", VoteCount: 100},
		{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Second movie", VoteCount: 100},
		{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "Third movie", VoteCount: 100},
	}
	entries := make([]frontend.RowEntry, 0, len(titles))
	for n := range titles {
		entries = append(entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &titles[n]})
	}
	sit := core.HomeSituation{Now: time.Now(), Device: core.DeviceDesktop, LibraryID: 1}
	neutral := func(id string) []frontend.Row {
		return []frontend.Row{{ID: id, Title: "Recently Added", Kind: "recently-added", Purpose: frontend.RowRecentlyAdded,
			Entries: entries}}
	}
	readRows := func(ctx context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
		return experience.LayoutRows(ctx, a.personalize, nil, req, sit, neutral("library.recent.1"))
	}
	exp := frontendtest.Experience{
		RowsFunc: readRows,
		ViewsFunc: func(context.Context, *core.User) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", Name: "Movies", Type: core.TypeMovie}}, nil
		},
		UserDataFunc: func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]frontend.WatchStatus, error) {
			return nil, nil
		},
	}
	host := frontend.Host{
		Identity: frontendtest.Identity{
			ResolveFunc: func(context.Context, string) (*core.User, error) { return viewer, nil },
			ResolveDeviceFunc: func(context.Context, string, core.Device) (*core.User, time.Time, error) {
				return viewer, time.Now().Add(time.Hour), nil
			},
		},
		Experience: exp, ProfileRowPages: a.personalize, PageFreshness: a.browseFreshness, Sessions: frontendtest.Sessions{},
	}
	mount := func(surface frontend.Frontend) frontend.Instance {
		t.Helper()
		inst, err := surface.Mount(ctx, host)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = inst.Close(context.Background()) })
		return inst
	}
	inst := mount(silo.Frontend{MachineID: "test"})
	velaApp := mount(vela.Frontend{ReplayKey: make([]byte, 32)})
	jellyfin := mount(mediabrowser.Jellyfin{MachineID: "test"})
	assertFrontend := func(frontend frontend.Instance, path string, want bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			r := httptest.NewRequest("GET", path, nil)
			r.Header.Set("Authorization", "Bearer viewer")
			r.Header.Set("X-Emby-Token", "viewer")
			r.Header.Set("X-Emby-Device-Id", "viewer-device")
			r.Header.Set("X-Vela-Device-Id", "viewer-device")
			w := httptest.NewRecorder()
			frontend.Handler().ServeHTTP(w, r)
			if w.Code == 200 && strings.Contains(w.Body.String(), "Recently Added") == want {
				return
			}
			// Jellyfin warms a changed list asynchronously. A stale visible
			// shelf must disappear on the first read after hiding it.
			if !want || time.Now().After(deadline) {
				t.Fatalf("%s: %d %s, wanted row visible=%v", path, w.Code, w.Body, want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	request := func(method, path, body string, want int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer viewer")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, w.Code, want, w.Body)
		}
		return w.Body.Bytes()
	}
	const home = "/api/v2/home/layout"
	const movies = "/api/v2/library/1/layout"
	assertSilo := func(path string, want bool) {
		t.Helper()
		var doc struct{ Sections []struct{ ID string } }
		if err := json.Unmarshal(request("GET", path, "", 200), &doc); err != nil || (len(doc.Sections) == 1) != want {
			t.Fatalf("Silo %s visibility = %+v, want %v: %v", path, doc, want, err)
		}
	}
	assertShared := func(placement frontend.Placement, user *core.User, want bool) {
		t.Helper()
		view := ""
		section := "home"
		if placement == frontend.PlacementLibrary {
			view, section = "1", "library:1"
		}
		// Vela and Jellyfin's neutral shelves pass through LayoutRows.
		rows, err := readRows(ctx, frontend.RowRequest{Viewer: user, Placement: placement, ViewID: view})
		if err != nil || (len(rows) == 1) != want {
			t.Fatalf("neutral %s visibility = %+v, want %v: %v", section, rows, want, err)
		}
		// Plex's native hubs use a different producer ID for this shelf.
		hubs, err := a.personalize.FinalizeHome(ctx, user, core.HubContext{Now: sit.Now}, section,
			[]core.Hub{{ID: "movie.recentlyadded.1", Title: "Recently Added", Items: titles}})
		if err != nil || (len(hubs) == 1) != want {
			t.Fatalf("Plex %s visibility = %+v, want %v: %v", section, hubs, want, err)
		}
	}
	profile := "/api/v2/profile/sections"
	hide := `{"overrides":[{"section_id":"library.recent.1","hidden":true}]}`
	assertSilo(home, true)
	assertSilo(movies, true)
	assertFrontend(velaApp, "/vela/v0/rows", true)
	assertFrontend(jellyfin, "/UserViews", true)
	request("PUT", profile, hide, 204)
	assertSilo(home, false)
	assertSilo(movies, true)
	assertShared(frontend.PlacementHome, viewer, false)
	assertShared(frontend.PlacementHome, other, true)
	assertFrontend(velaApp, "/vela/v0/rows", false)
	assertFrontend(jellyfin, "/UserViews", false)
	request("GET", "/api/v2/home/sections/library.recent.1/items", "", 404)
	settings := request("GET", profile+"/settings", "", 200)
	if !strings.Contains(string(settings), `"hidden":true`) || !strings.Contains(string(settings), "Recently Added") {
		t.Fatalf("hidden section missing from editor: %s", settings)
	}
	request("PUT", profile+"?scope=library&library_id=1", hide, 204)
	assertSilo(movies, false)
	assertShared(frontend.PlacementLibrary, viewer, false)
	assertShared(frontend.PlacementLibrary, other, true)
	assertFrontend(velaApp, "/vela/v0/rows?placement=library&libraryId=1", false)
	request("DELETE", profile, "", 204)
	assertSilo(home, true)
	assertSilo(movies, false)
	librarySettings := request("GET", profile+"/settings?scope=library&library_id=1", "", 200)
	var hidden struct {
		Items []struct {
			ID     string
			Hidden bool
		}
	}
	if err := json.Unmarshal(librarySettings, &hidden); err != nil || len(hidden.Items) != 1 || !hidden.Items[0].Hidden {
		t.Fatalf("hidden library row missing from settings: %s (%v)", librarySettings, err)
	}
	request("PUT", profile+"?scope=library&library_id=1", `{"overrides":[{"section_id":"`+hidden.Items[0].ID+`","hidden":false}]}`, 204)
	assertSilo(movies, true)
	assertFrontend(velaApp, "/vela/v0/rows?placement=library&libraryId=1", true)
	assertFrontend(jellyfin, "/UserViews", true)
	request("PUT", profile+"?scope=library&library_id=2", hide, 404)

	// The console saves a configured design row and viewer placement into
	// the same page. A previously cached Silo section read must update.
	request("GET", "/api/v2/home/sections", "", 200)
	page, _ := a.personalize.Page(ctx, core.PageHome)
	page.ListOrder = true
	page.Rows = []core.Row{{ID: "rrecent01", Name: "New in {library}", Source: core.RowSource{Kind: "recently-added"},
		Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: core.Audience{Mode: core.AudienceEveryone}}}}
	page.Variants = []core.PageVariant{{Viewer: viewer.ID, Rows: []core.RowOverride{{Row: "rrecent01",
		Placement: &core.RowPlacement{Mode: core.PlacementHide, Audience: core.Audience{Mode: core.AudienceEveryone}}}}}}
	if _, err := a.personalize.SavePage(ctx, page); err != nil {
		t.Fatal(err)
	}
	assertSilo(home, false)
	if settings := request("GET", profile+"/settings", "", 200); !strings.Contains(string(settings), `"title":"New in"`) || strings.Contains(string(settings), "{library}") {
		t.Fatalf("hidden configured row title was not formatted: %s", settings)
	}
	if body := request("GET", "/api/v2/home/sections", "", 200); strings.Contains(string(body), "library.recent.1") {
		t.Fatalf("cached Silo feed exposed a console-hidden section: %s", body)
	}
}
