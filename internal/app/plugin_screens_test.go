package app

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestPluginScreenNavigationUsesPublishedLibraryID(t *testing.T) {
	ctx := t.Context()
	a := setupTestApp(t, true)
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 99, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const pluginID, kindKey = "community.example.games", "game"
	mgr := a.pluginsRT.mgr
	preview, err := mgr.PreviewInstall(ctx, plugins.Source{
		Kind: "studio",
		Manifest: []byte(`{
			"id": "community.example.games", "version": "1.0.0", "name": "Games",
			"description": "Adds a game library",
			"ether": {
				"protocol": 1, "kind": "content", "summary": "Adds a game library",
				"runtime": {"kind": "hosted", "entry": "plugin.js"},
				"capabilities": ["catalog_provider", "kind_resolver", "screens"],
				"contributes": {
					"mediaKinds": [{
						"key": "game", "label": "Games", "library": {"name": "Games"},
						"levels": [{"key": "game", "label": "Game", "playable": true}],
						"present": {"vela": {"type": "movies"}},
						"sync": {"mode": "push"}
					}],
					"screens": [{"id": "games", "title": "Games", "libraryKind": "game", "pages": {"index": "games.json"}}]
				}
			}
		}`),
		Files: map[string][]byte{
			"plugin.js":  []byte(`function handle(req) { return {status: 200, body: {status: "ok"}}; }`),
			"games.json": []byte(`{"schema":1,"kind":"screen","renderer":19,"tree":{"type":"box"}}`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	lib, err := a.libraries.ByPluginKind(ctx, pluginID, kindKey)
	if err != nil {
		t.Fatal(err)
	}
	exp, err := a.newSurfaceExperience("vela", *a.artwork)
	if err != nil {
		t.Fatal(err)
	}
	views, err := exp.Views(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	var libraryID string
	for _, view := range views {
		if view.PluginID == pluginID && view.KindKey == kindKey {
			libraryID = view.ID
		}
	}
	if want := strconv.FormatInt(int64(lib.ID), 10); libraryID != want {
		t.Fatalf("published library ID = %q, want %q", libraryID, want)
	}

	svc := surfaceScreens{app: a, surface: "vela"}
	check := func(viewer *core.User, wantLibrary string) {
		t.Helper()
		raw, err := svc.ScreenNavigation(ctx, viewer, frontend.ScreenClient{Renderer: 19})
		if err != nil {
			t.Fatal(err)
		}
		var nav []map[string]any
		if err := json.Unmarshal(raw, &nav); err != nil || len(nav) != 1 || nav[0]["id"] != "games" {
			t.Fatalf("games navigation missing: %s (%v)", raw, err)
		}
		got, present := nav[0]["library"]
		if (wantLibrary == "" && present) || (wantLibrary != "" && got != wantLibrary) {
			t.Fatalf("navigation = %s, want optional library %q", raw, wantLibrary)
		}
	}
	check(owner, libraryID)
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := local.CreateViewer(ctx, "games-viewer", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.PolicyUser(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	check(viewer, libraryID)
	restricted := *viewer
	restricted.AllowedLibraries = []core.LibraryID{core.LibraryMovies}
	if err := a.users.UpdateUser(ctx, restricted); err != nil {
		t.Fatal(err)
	}
	check(viewer, "")

	if err := a.libraries.SetHidden(ctx, lib.ID, true); err != nil {
		t.Fatal(err)
	}
	check(owner, "")
	if err := a.libraries.SetHidden(ctx, lib.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := a.libraries.SetPresent(ctx, lib.ID, core.Presentations{}); err != nil {
		t.Fatal(err)
	}
	check(owner, "")
}
