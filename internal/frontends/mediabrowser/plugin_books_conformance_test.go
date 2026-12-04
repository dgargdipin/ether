package mediabrowser_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	_ "github.com/braedonsaunders/ether/internal/notinterested"
	_ "github.com/braedonsaunders/ether/internal/watchlist"
)

func TestPluginBooksBrowseConformance(t *testing.T) {
	ctx := t.Context()
	mgr, items, catalog, st := newPluginLibraryCatalog(t)
	const plugin = "ether.books"
	// Mirror the Books plugin's single playable level and MediaBrowser
	// presentation. The music control exercises the neighboring route.
	kinds := []struct {
		key, name, level, role, media, itemType, mediaType string
	}{
		{"books", "Books", "book", "book", "book", "Book", "Book"},
		{"audiobooks", "Audiobooks", "audiobook", "audiobook", "audiobook", "AudioBook", "Audio"},
		{"music", "Music", "track", "track", "music", "Audio", "Audio"},
	}
	var declarations []any
	for _, k := range kinds {
		declarations = append(declarations, map[string]any{
			"key": k.key, "label": k.name, "media": k.media,
			"library": map[string]any{"name": k.name},
			"levels":  []map[string]any{{"key": k.level, "label": k.name, "role": k.role, "playable": true}},
			"present": map[string]any{
				"vela":         map[string]string{"type": "movies"},
				"mediaBrowser": map[string]any{"collectionType": k.key, "itemTypes": map[string]string{k.level: k.itemType}},
			},
			"sync": map[string]string{"mode": "push"},
		})
	}
	installLibraryFixture(t, mgr, map[string]any{
		"id": plugin, "name": "Books", "version": "1.0.0",
		"ether": map[string]any{
			"protocol": 1, "kind": "content", "summary": "Books library fixture",
			"runtime":      map[string]string{"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": []string{"catalog_provider"},
			"contributes":  map[string]any{"mediaKinds": declarations},
		},
	})
	for _, k := range kinds {
		if _, err := items.KindUpsert(ctx, plugin, k.key, []core.KindItem{
			{ID: "one", Level: k.level, Title: k.name + " item", Playable: true},
		}); err != nil {
			t.Fatal(err)
		}
	}

	type dto struct {
		ID, Name, Type, MediaType, CollectionType string
		IsFolder                                  bool
		Subviews                                  []string
	}
	type result struct {
		Items            []dto
		TotalRecordCount int
	}
	// Jellyfin Web takes the native Books route, Android TV uses its generic
	// grid, and Emby Web and Theater share the books and mixed list routes.
	for _, client := range []struct {
		name              string
		protocol          core.Protocol
		books, audiobooks string
	}{
		{"Jellyfin Web", "jellyfin", "books", "books"},
		{"Jellyfin Android TV", "jellyfin", "", ""},
		{"Emby Web", "emby", "books", "mixed"},
		{"Emby Theater", "emby", "books", "mixed"},
	} {
		t.Run(client.name, func(t *testing.T) {
			exp, viewer, ident := newPluginLibraryExperience(t, st, catalog, client.protocol)
			host := frontend.Host{Identity: ident, Experience: exp}
			var inst frontend.Instance
			var err error
			if client.protocol == "jellyfin" {
				inst, err = (mediabrowser.Jellyfin{MachineID: "books-jf"}).Mount(ctx, host)
			} else {
				inst, err = (mediabrowser.Emby{MachineID: "books-emby"}).Mount(ctx, host)
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = inst.Close(ctx) })
			get := func(t *testing.T, path string, out any) {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, path, nil)
				// These routes need only client identity and the token.
				r.Header.Set("Authorization", fmt.Sprintf(`MediaBrowser Client="%s", Token="grant"`, client.name))
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), out) != nil {
					t.Fatalf("%s: HTTP %d %s", path, w.Code, w.Body.String())
				}
			}
			uid, err := ids.GUID(ids.User, viewer.ID)
			if err != nil {
				t.Fatal(err)
			}
			user := "/Users/" + uid
			latestSections := map[string]bool{}
			if client.protocol == "emby" {
				var home struct {
					Items []struct{ SectionType, CollectionID string }
				}
				get(t, user+"/HomeSections", &home)
				for _, section := range home.Items {
					if section.SectionType == "LatestMedia" {
						latestSections[section.CollectionID] = true
					}
				}
			}
			for _, path := range []string{"/UserViews", user + "/Views"} {
				itemsPath := "/Items"
				if path != "/UserViews" {
					itemsPath = user + itemsPath
				}
				var views result
				get(t, path, &views)
				for _, k := range kinds {
					t.Run(path+"/"+k.key, func(t *testing.T) {
						var view dto
						for _, item := range views.Items {
							if item.Name == k.name {
								view = item
								break
							}
						}
						wantCollection := map[string]string{"books": client.books, "audiobooks": client.audiobooks, "music": "music"}[k.key]
						checkView := func(got dto) {
							t.Helper()
							if got.ID == "" || got.Type != "CollectionFolder" || !got.IsFolder || got.CollectionType != wantCollection {
								t.Errorf("view = %+v, want CollectionFolder with collection type %q", got, wantCollection)
							}
							if client.protocol == "emby" && k.key == "books" && (len(got.Subviews) == 0 || got.Subviews[0] != "books") {
								t.Errorf("Emby Books tab needs the books subview, got %v", got.Subviews)
							}
						}
						checkView(view)
						if view.ID == "" {
							return
						}
						var detail dto
						get(t, itemsPath+"/"+view.ID, &detail)
						checkView(detail)
						checkItem := func(path string, list []dto) {
							t.Helper()
							if len(list) != 1 || list[0].Type != k.itemType || list[0].MediaType != k.mediaType || list[0].IsFolder || list[0].Name != k.name+" item" {
								t.Errorf("%s: items = %+v, want %s/%s leaf", path, list, k.itemType, k.mediaType)
							}
						}
						parent := "?ParentId=" + view.ID
						if client.protocol == "emby" && !latestSections[view.ID] {
							t.Errorf("Emby home is missing the Latest section for %s", view.Name)
						}
						var latest []dto
						get(t, itemsPath+"/Latest"+parent, &latest)
						checkItem("Latest", latest)
						bookItemCount := 1
						if k.key == "music" {
							bookItemCount = 0
						}
						for _, q := range []struct {
							query string
							total int
						}{
							{"", 1},
							{"&Recursive=true", 1},
							{"&Recursive=false&IncludeItemTypes=Folder,AudioBook,Book", bookItemCount},
							{"&Recursive=true&IncludeItemTypes=AudioBook,Book", bookItemCount},
							{"&Recursive=true&IncludeItemTypes=" + k.itemType, 1},
							{"&IncludeItemTypes=Folder", 0},
							{"&IncludeItemTypes=BoxSet", 0},
							{"&Recursive=true&IncludeItemTypes=MusicAlbum", 0},
						} {
							var page result
							path := itemsPath + parent + q.query
							get(t, path, &page)
							if page.TotalRecordCount != q.total || len(page.Items) != q.total {
								t.Errorf("%s: page = %+v, want %d items", path, page, q.total)
							} else if q.total > 0 {
								checkItem(path, page.Items)
							}
						}
					})
				}
			}
		})
	}
}
