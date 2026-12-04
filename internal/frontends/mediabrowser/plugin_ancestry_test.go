package mediabrowser_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
)

func TestPluginLibraryAncestryAndVideoQueries(t *testing.T) {
	ctx := t.Context()
	mgr, items, catalog, st := newPluginLibraryCatalog(t, core.LibraryMovies, core.LibraryShows)
	const plugin = "test.plugin-ancestry"
	installLibraryFixture(t, mgr, map[string]any{
		"id": plugin, "name": "Ancestry Fixture", "version": "1.0.0",
		"ether": map[string]any{
			"protocol": 1, "kind": "content", "summary": "Music and video fixture",
			"runtime":      map[string]string{"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": []string{"catalog_provider"},
			"contributes": map[string]any{"mediaKinds": []any{
				map[string]any{
					"key": "music", "label": "Music", "media": "music",
					"library": map[string]string{"name": "Music"},
					"levels": []map[string]any{
						{"key": "artist", "label": "Artist", "role": "artist", "container": true},
						{"key": "album", "label": "Album", "role": "album", "container": true},
						{"key": "track", "label": "Track", "role": "track", "playable": true},
					},
					"present": map[string]any{
						"mediaBrowser": map[string]any{"collectionType": "music", "itemTypes": map[string]string{
							"artist": "MusicArtist", "album": "MusicAlbum", "track": "Audio",
						}},
					},
					"sync": map[string]string{"mode": "push"},
				},
				map[string]any{
					"key": "films", "label": "Films", "media": "video",
					"library": map[string]string{"name": "Films"},
					"levels":  []map[string]any{{"key": "film", "label": "Film", "playable": true}},
					"present": map[string]any{
						"mediaBrowser": map[string]any{"collectionType": "movies", "itemTypes": map[string]string{"film": "Movie"}},
					},
					"sync": map[string]string{"mode": "push"},
				},
			}},
		},
	})
	for kind, titles := range map[string][]core.KindItem{
		"music": {
			{ID: "artist", Level: "artist", Title: "Artist"},
			{ID: "album", Level: "album", ParentID: "artist", Title: "Album"},
			{ID: "track", Level: "track", ParentID: "album", Title: "Track", Playable: true},
		},
		"films": {{ID: "film", Level: "film", Title: "Film", Playable: true}},
	} {
		if _, err := items.KindUpsert(ctx, plugin, kind, titles); err != nil {
			t.Fatal(err)
		}
	}
	itemIDs := map[string]string{}
	viewIDs := map[string]string{}
	for id, kind := range map[string]string{"artist": "music", "album": "music", "track": "music", "film": "films"} {
		item, lib, err := items.GetByExternal(ctx, plugin, kind, id)
		if err != nil {
			t.Fatal(err)
		}
		itemIDs[id] = ids.RatingKeyGUID(item.Key)
		viewIDs[kind], err = ids.GUID(ids.View, int64(lib))
		if err != nil {
			t.Fatal(err)
		}
	}
	exp, _, ident := newPluginLibraryExperience(t, st, catalog, "jellyfin")
	inst, err := (mediabrowser.Jellyfin{MachineID: "ancestry-test"}).Mount(ctx, frontend.Host{Identity: ident, Experience: exp})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(ctx) })
	get := func(target string, out any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/jellyfin"+target, nil)
		r.Header.Set("X-Emby-Token", "grant")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d %s", target, w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatalf("%s: %v", target, err)
		}
	}

	type dto struct {
		ID, Type, ParentID, AlbumID, CollectionType string
	}
	for _, tc := range []struct {
		item, kind, collectionType, parent string
	}{
		{"artist", "music", "music", viewIDs["music"]},
		{"track", "music", "music", itemIDs["album"]},
		{"film", "films", "movies", viewIDs["films"]},
	} {
		var detail dto
		target := "/Items/" + itemIDs[tc.item]
		get(target, &detail)
		if detail.ParentID != tc.parent || (tc.item == "track" && detail.AlbumID != tc.parent) {
			t.Fatalf("%s detail: %+v", tc.item, detail)
		}
		var ancestors []dto
		get(target+"/Ancestors", &ancestors)
		if len(ancestors) == 0 {
			t.Fatalf("%s has no ancestors", tc.item)
		}
		folder := ancestors[len(ancestors)-1]
		if folder.ID != viewIDs[tc.kind] || folder.Type != "CollectionFolder" || folder.CollectionType != tc.collectionType {
			t.Fatalf("%s ancestors: %+v", tc.item, ancestors)
		}
		if tc.item == "track" && (len(ancestors) != 3 || ancestors[0].ID != itemIDs["album"] || ancestors[1].ID != itemIDs["artist"]) {
			t.Fatalf("track ancestors: %+v", ancestors)
		}
	}

	const videoTypes = "IncludeItemTypes=Movie,Series,Episode"
	for _, tc := range []struct{ query, item, parent string }{
		{videoTypes, "film", viewIDs["films"]},
		{"ParentId=" + viewIDs["music"] + "&" + videoTypes, "", ""},
		{"ParentId=" + viewIDs["music"] + "&IncludeItemTypes=Audio", "track", itemIDs["album"]},
	} {
		var listed struct {
			Items            []dto
			TotalRecordCount int
		}
		get("/Items?Recursive=true&SortBy=DateCreated&SortOrder=Descending&"+tc.query, &listed)
		var latest []dto
		get("/Items/Latest?GroupItems=false&"+tc.query, &latest)
		for _, rows := range [][]dto{listed.Items, latest} {
			if tc.item == "" {
				if len(rows) != 0 {
					t.Fatalf("%s leaked music: %+v", tc.query, rows)
				}
			} else if len(rows) != 1 || rows[0].ID != itemIDs[tc.item] || rows[0].ParentID != tc.parent {
				t.Fatalf("%s: %+v", tc.query, rows)
			}
		}
	}

	var byID struct{ Items []dto }
	get("/Items?Ids="+itemIDs["track"]+","+itemIDs["film"]+"&"+videoTypes, &byID)
	if len(byID.Items) != 1 || byID.Items[0].ID != itemIDs["film"] {
		t.Fatalf("video query by ID: %+v", byID.Items)
	}
}
