package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestCatalogueSourcesMultiKindContentIntegrationPerKindCountsAndLibraries(t *testing.T) {
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	db := store.OpenTest(t)
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	libs, err := libraries.New(ctx, db, libraries.Options{})
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := plugins.New(plugins.Deps{
		DB:       db,
		Registry: extend.New(),
		Logger:   log,
		IsLeader: func() bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterRuntime("hosted", func(plugins.Installed) (plugins.Runtime, error) {
		return nil, nil
	})
	items, err := pluginitems.New(ctx, db, pluginitems.Options{Logger: log, DisableWriteChunkBudget: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(items.Close)
	a := &App{
		cfg:       cfg,
		db:        db,
		log:       log,
		libraries: libs,
		pluginsRT: &pluginRuntime{mgr: mgr, pluginitems: items},
	}

	rawMan, err := json.Marshal(map[string]any{
		"id":      "community.example.shelf",
		"version": "1.0.0",
		"name":    "Shelf",
		"ether": map[string]any{
			"protocol":     1,
			"kind":         "content",
			"summary":      "Comics and audiobooks from Shelf",
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": []string{"catalog_provider"},
			"contributes": map[string]any{
				"mediaKinds": []map[string]any{
					{
						"key":     "comics",
						"label":   "Comics",
						"media":   "book",
						"library": map[string]any{"name": "Comics"},
						"levels": []map[string]any{
							{"key": "series", "label": "Series"},
							{"key": "issue", "label": "Issue", "parent": "series", "launchable": true},
						},
						"sync": map[string]any{"mode": "push"},
					},
					{
						"key":     "audiobooks",
						"label":   "Audiobooks",
						"media":   "audiobook",
						"library": map[string]any{"name": "Audiobooks"},
						"levels":  []map[string]any{{"key": "audiobook", "label": "Audiobook", "playable": true}},
						"sync":    map[string]any{"mode": "push"},
					},
				},
				"integrations": []map[string]any{
					{
						"key":            "shelf",
						"role":           "catalog",
						"label":          "Shelf Server",
						"description":    "Sync comics and audiobooks from your Shelf server.",
						"mediaKinds":     []string{"comics", "audiobooks"},
						"defaultEnabled": true,
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	prev, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{
		Kind:     "studio",
		Manifest: rawMan,
		Files: map[string][]byte{
			"dist/plugin.js": []byte(`function handle(req) { return { status: 200, body: { status: "ok" } }; }`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := a.pluginsRT.mgr.Install(ctx, prev, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}

	comicsLib, err := a.libraries.UpsertPluginLibrary(ctx, rec.ID, "comics", libraries.PluginLibraryDecl{Name: "Comics"})
	if err != nil {
		t.Fatal(err)
	}
	audioLib, err := a.libraries.UpsertPluginLibrary(ctx, rec.ID, "audiobooks", libraries.PluginLibraryDecl{Name: "Audiobooks"})
	if err != nil {
		t.Fatal(err)
	}

	kinds := rec.Manifest.EffectiveEther().Contributes.MediaKinds
	if _, err := a.pluginsRT.pluginitems.UpsertKind(ctx, rec.ID, comicsLib.ID, kinds[0], false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.pluginitems.UpsertKind(ctx, rec.ID, audioLib.ID, kinds[1], false); err != nil {
		t.Fatal(err)
	}

	c := &librariesConsole{app: a}
	fetchSources := func() map[string]catalogueSource {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/catalogue-sources?includeDisabled=true", nil)
		w := httptest.NewRecorder()
		c.handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET /catalogue-sources status=%d body=%s", w.Code, w.Body.String())
		}
		var payload struct {
			Sources []catalogueSource `json:"sources"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		byID := make(map[string]catalogueSource, len(payload.Sources))
		for _, s := range payload.Sources {
			byID[s.ID] = s
		}
		return byID
	}

	// Before any items are synced, per-kind integration entries must not report a
	// premature 0 count, while still attaching their non-selectable plugin libraries.
	before := fetchSources()
	comicsID := core.PluginCatalogueSourceID(rec.ID, "comics", "shelf")
	audioID := core.PluginCatalogueSourceID(rec.ID, "audiobooks", "shelf")
	if got := before[comicsID]; got.ItemCount != nil {
		t.Fatalf("unsynced comics entry ItemCount=%v, want nil", *got.ItemCount)
	} else if len(got.Libraries) != 1 || got.Libraries[0].ID != comicsLib.ID {
		t.Fatalf("comics entry Libraries=%+v, want [%d]", got.Libraries, comicsLib.ID)
	}
	if got := before[audioID]; got.ItemCount != nil {
		t.Fatalf("unsynced audiobooks entry ItemCount=%v, want nil", *got.ItemCount)
	} else if len(got.Libraries) != 1 || got.Libraries[0].ID != audioLib.ID {
		t.Fatalf("audiobooks entry Libraries=%+v, want [%d]", got.Libraries, audioLib.ID)
	}

	// Upsert 1 series container + 3 launchable issues in comics, and 2 audiobooks.
	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, rec.ID, "comics", []core.KindItem{
		{ID: "series-1", Level: "series", Title: "Saga"},
		{ID: "issue-1", Level: "issue", ParentID: "series-1", Title: "Saga #1"},
		{ID: "issue-2", Level: "issue", ParentID: "series-1", Title: "Saga #2"},
		{ID: "issue-3", Level: "issue", ParentID: "series-1", Title: "Saga #3"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, rec.ID, "audiobooks", []core.KindItem{
		{ID: "ab-1", Level: "audiobook", Title: "Project Hail Mary", Playable: true},
		{ID: "ab-2", Level: "audiobook", Title: "Piranesi", Playable: true},
	}); err != nil {
		t.Fatal(err)
	}

	after := fetchSources()
	if got := after[comicsID]; got.ItemCount == nil || *got.ItemCount != 3 {
		t.Fatalf("comics entry ItemCount=%v, want 3 launchable issues", got.ItemCount)
	}
	if got := after[audioID]; got.ItemCount == nil || *got.ItemCount != 2 {
		t.Fatalf("audiobooks entry ItemCount=%v, want 2 audiobooks", got.ItemCount)
	}
}
