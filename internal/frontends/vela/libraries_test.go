package vela

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type librarySlotScreens struct{ frontend.PluginScreens }

func (librarySlotScreens) ScreenNavigation(_ context.Context, _ *frontend.Viewer, client frontend.ScreenClient) (json.RawMessage, error) {
	if client.Renderer < 26 {
		return json.RawMessage(`[]`), nil
	}
	return json.RawMessage(`[{"kind":"screen","id":"games","title":"Games","library":"38","page":"index","document":{"renderer":26,"href":"/vela/v0/screens/games/pages/index/document"}}]`), nil
}

func (librarySlotScreens) ScreenSurfaces(context.Context, *frontend.Viewer, frontend.ScreenClient) (json.RawMessage, error) {
	return json.RawMessage(`[]`), nil
}

func TestVelaLibrarySlotNavigation(t *testing.T) {
	views := []frontend.View{
		{ID: "38", Name: "Games", Type: frontend.TypeShow, PluginID: "games", KindKey: "game"},
		{ID: "1", Name: "Movies", Type: frontend.TypeMovie},
		{ID: "61", Name: "Books", Type: frontend.TypeMovie, PluginID: "books", KindKey: "book"},
	}
	exp := cachedBootstrapExperience{Experience: frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) { return views, nil },
		LibraryItemsFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, id string, _ frontend.ItemQuery) (frontend.Page, error) {
			if id != "38" {
				t.Fatalf("direct browse used library %q", id)
			}
			return frontend.Page{}, nil
		},
	}}
	seal, err := encryption(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	i := &instance{seal: seal, host: frontend.Host{Identity: identityFake{}, Experience: exp, Screens: librarySlotScreens{}}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /vela/v0/bootstrap", i.bootstrap)
	mux.HandleFunc("GET /vela/v0/libraries", i.libraries)
	mux.HandleFunc("GET /vela/v0/libraries/{id}/items", i.libraryItems)
	for _, tc := range []struct {
		name, listRenderer, bootstrapRenderer string
		wantLibraries                         []string
		wantScreen                            bool
	}{
		{"published client", "", "26", []string{"1", "61"}, true},
		{"explicit older renderer", "26", "26", []string{"1", "61"}, true},
		{"no compatible document", "25", "25", []string{"38", "1", "61"}, false},
		{"slot-aware client", "27", "27", []string{"38", "1", "61"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetch := func(path, renderer string) object {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.Header.Set("Authorization", "Bearer token")
				r.Header.Set("X-Vela-Device-Id", "device")
				if renderer != "" {
					r.Header.Set("X-Vela-Screen-Renderer", renderer)
				}
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, r)
				var out object
				if err := json.Unmarshal(w.Body.Bytes(), &out); w.Code != http.StatusOK || err != nil {
					t.Fatalf("%s: %d %s (%v)", path, w.Code, w.Body.String(), err)
				}
				return out
			}
			nav := fetch("/vela/v0/bootstrap", tc.bootstrapRenderer)["navigation"].([]any)
			if tc.wantScreen {
				if len(nav) != 1 || nav[0].(object)["id"] != "games" || nav[0].(object)["library"] != "38" {
					t.Fatalf("navigation = %v, want one screen for library 38", nav)
				}
			} else if len(nav) != 0 {
				t.Fatalf("navigation = %v, want no compatible screen", nav)
			}

			const listPath = "/vela/v0/libraries?limit=1"
			var gotLibraries []string
			path := listPath
			for idx := range tc.wantLibraries {
				page := fetch(path, tc.listRenderer)
				for _, item := range page["items"].([]any) {
					gotLibraries = append(gotLibraries, item.(object)["id"].(string))
				}
				cursor, more := page["nextCursor"].(string)
				if more != (idx+1 < len(tc.wantLibraries)) {
					t.Fatalf("unexpected continuation at page %d: %v", idx+1, page)
				}
				if !more {
					break
				}
				path = listPath + "&cursor=" + url.QueryEscape(cursor)
			}
			if !slices.Equal(gotLibraries, tc.wantLibraries) {
				t.Fatalf("library tabs = %v, want %v", gotLibraries, tc.wantLibraries)
			}
			fetch("/vela/v0/libraries/38/items", tc.listRenderer)
		})
	}
}

func TestProjectLibrary(t *testing.T) {
	cases := []struct {
		name       string
		present    frontend.Presentations
		wantType   frontend.MediaType
		wantNative string
		wantOK     bool
	}{
		{
			name:    "absent vela is unpublished",
			present: frontend.Presentations{},
		},
		{
			name: "plex and mediabrowser alone do not publish to vela",
			present: frontend.Presentations{
				Plex:         &core.PlexPresentation{Base: "movie"},
				MediaBrowser: &frontend.MediaBrowserPresentation{CollectionType: "tvshows"},
			},
		},
		{
			name: "vela movies",
			present: frontend.Presentations{
				Vela: &frontend.VelaPresentation{Type: "movies"},
			},
			wantType:   frontend.TypeMovie,
			wantNative: "movies",
			wantOK:     true,
		},
		{
			name: "vela shows",
			present: frontend.Presentations{
				Vela: &frontend.VelaPresentation{Type: "shows"},
			},
			wantType:   frontend.TypeShow,
			wantNative: "shows",
			wantOK:     true,
		},
		{
			name: "adapterOnly hides vela",
			present: frontend.Presentations{
				AdapterOnly: true,
				Vela:        &frontend.VelaPresentation{Type: "movies"},
			},
		},
		{
			name: "unknown vela type is ignored",
			present: frontend.Presentations{
				Vela: &frontend.VelaPresentation{Type: "music"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotType, gotNative, gotOK := ProjectLibrary(tc.present, frontend.TypeMovie)
			if gotType != tc.wantType || gotNative != tc.wantNative || gotOK != tc.wantOK {
				t.Fatalf("ProjectLibrary(%+v) = (%q, %q, %v), want (%q, %q, %v)",
					tc.present, gotType, gotNative, gotOK, tc.wantType, tc.wantNative, tc.wantOK)
			}
		})
	}
}

func TestVelaLibrariesPolicyAndPaging(t *testing.T) {
	views := []frontend.View{{ID: "23", Name: "Owner filter", Type: frontend.TypeMovie, Revision: "one"}, {ID: "71", Name: "Plugin shows", Type: frontend.TypeShow, PluginID: "plugin", KindKey: "series"}}
	calls := 0
	exp := frontendtest.Experience{
		ViewsFunc: func(_ context.Context, v *frontend.Viewer) ([]frontend.View, error) {
			if v.ID != 1 {
				t.Fatal("viewer identity lost")
			}
			return views, nil
		},
		LibraryItemsFunc: func(_ context.Context, v *frontend.Viewer, d frontend.Device, id string, q frontend.ItemQuery) (frontend.Page, error) {
			calls++
			if v.ID != 1 || d.ID != "device" || id != "23" || !q.NoTotal {
				t.Fatal("unscoped/counting library browse", id, q)
			}
			if q.Sort != frontend.SortTitle || q.Filter.Years[0] != 2025 || q.Watched == nil || *q.Watched {
				t.Fatal("query not preserved", q)
			}
			all := []frontend.Title{{Key: core.MovieKey(1), Title: "A"}, {Key: core.MovieKey(2), Title: "B"}, {Key: core.MovieKey(3), Title: "C"}}
			start := min(q.Offset, len(all))
			end := min(start+q.Limit, len(all))
			return frontend.Page{Items: all[start:end]}, nil
		},
	}
	seal, err := encryption(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	i := &instance{seal: seal, host: frontend.Host{Identity: identityFake{}, Experience: exp}}
	request := func(target, id string, items bool) (int, object) {
		r := httptest.NewRequest("GET", target, nil)
		r.SetPathValue("id", id)
		r.Header.Set("Authorization", "Bearer token")
		r.Header.Set("X-Vela-Device-Id", "device")
		w := httptest.NewRecorder()
		if items {
			i.libraryItems(w, r)
		} else {
			i.libraries(w, r)
		}
		var out object
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return w.Code, out
	}
	status, list := request("/vela/v0/libraries?limit=1", "", false)
	if status != 200 || list["continuation"] != "more" {
		t.Fatal(status, list)
	}
	cursor := list["nextCursor"].(string)
	status, list = request("/vela/v0/libraries?limit=1&cursor="+url.QueryEscape(cursor), "", false)
	if status != 200 || list["items"].([]any)[0].(map[string]any)["id"] != "71" {
		t.Fatal(status, list)
	}
	views[0].Revision = "two"
	if status, _ := request("/vela/v0/libraries?limit=1&cursor="+url.QueryEscape(cursor), "", false); status != 409 {
		t.Fatal("changed library definition reused cursor", status)
	}
	status, page := request("/vela/v0/libraries/23/items?limit=2&year=2025&played=false", "23", true)
	if status != 200 || page["continuation"] != "more" || calls != 2 {
		t.Fatal("bounded lookahead failed", status, page, calls)
	}
	entries := page["items"].([]any)
	if entries[0].(map[string]any)["receiptToken"] != "" {
		t.Fatal("invented attribution")
	}
	next := page["nextCursor"].(string)
	status, page = request("/vela/v0/libraries/23/items?limit=2&year=2025&played=false&cursor="+url.QueryEscape(next), "23", true)
	if status != 200 || page["continuation"] != "exhausted" || len(page["items"].([]any)) != 1 {
		t.Fatal(status, page)
	}
	for _, target := range []struct {
		url, id string
		want    int
	}{{"/vela/v0/libraries/hidden/items", "hidden", 404}, {"/vela/v0/libraries/71/items?sort=title", "71", 400}, {"/vela/v0/libraries/23/items?year=2026&cursor=" + url.QueryEscape(next), "23", 409}} {
		before := calls
		if status, _ := request(target.url, target.id, true); status != target.want || calls != before {
			t.Fatal("query/visibility cursor fence failed", target, status, calls, before)
		}
	}
}
