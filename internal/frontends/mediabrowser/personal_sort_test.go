package mediabrowser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func TestRandomBrowseBoundedAndUncached(t *testing.T) {
	if cacheableBrowse(httptest.NewRequest(http.MethodGet, "/Items?SortBy=Random,SortName&Limit=20", nil)) {
		t.Fatal("SortBy=Random must not be frozen in browseCache")
	}
	if !cacheableBrowse(httptest.NewRequest(http.MethodGet, "/Items?SortBy=SortName&Limit=20", nil)) {
		t.Fatal("ordinary /Items browse should remain cacheable")
	}

	// Plugin libraries have no indexed shuffle: a bounded random window.
	var maxOffset int
	exp := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", LibraryID: 1, Name: "Adult", Type: "movie", KindKey: "scene", PluginID: "fixture", Native: "movies"}}, nil
		},
		LibraryItemsFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, _ string, q frontend.ItemQuery) (frontend.Page, error) {
			if q.Offset > maxOffset {
				maxOffset = q.Offset
			}
			return frontend.Page{
				Total: 100000,
				Items: []frontend.Title{{Key: frontend.MovieKey(1), Title: "A", Type: "movie"}},
			}, nil
		},
	}
	inst := mountJellyfinViewer(t, exp, frontend.Viewer{ID: 1, IsOwner: true})
	viewGUID, err := ids.GUID(ids.View, 1)
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/Items?ParentId="+viewGUID+"&SortBy=Random&Limit=20", nil)
		req.Header.Set("X-Emby-Token", "grant")
		inst.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d", rec.Code)
		}
	}
	if maxOffset > maxRandomBrowseWindow-20 {
		t.Fatalf("random browse offset %d exceeded bound %d", maxOffset, maxRandomBrowseWindow-20)
	}
}

// A catalogue library's Random asks the core for its shuffle at the page the
// app asked for. Pages of one listing share a scope (one seed); another
// library or sort direction is another listing.
func TestRandomBrowseUsesTheCatalogueShuffle(t *testing.T) {
	type call struct {
		sort   frontend.SortOrder
		offset int
		scope  string
	}
	var calls []call
	exp := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{
				{ID: "1", LibraryID: 1, Name: "Movies", Type: "movie", Native: "movies"},
				{ID: "2", LibraryID: 2, Name: "Shows", Type: "show", Native: "tvshows"},
			}, nil
		},
		LibraryItemsFunc: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, _ string, q frontend.ItemQuery) (frontend.Page, error) {
			calls = append(calls, call{q.Sort, q.Offset, core.BrowseScope(ctx)})
			return frontend.Page{Total: 25000, Items: []frontend.Title{{Key: frontend.MovieKey(1), Title: "A", Type: "movie"}}}, nil
		},
	}
	inst := mountJellyfinViewer(t, exp, frontend.Viewer{ID: 1, IsOwner: true})
	movies, _ := ids.GUID(ids.View, 1)
	shows, _ := ids.GUID(ids.View, 2)
	get := func(query string) call {
		t.Helper()
		calls = nil
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/Items?"+query, nil)
		req.Header.Set("X-Emby-Token", "grant")
		inst.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || len(calls) != 1 {
			t.Fatalf("%s: status %d, %d library reads", query, rec.Code, len(calls))
		}
		return calls[0]
	}
	first := get("parentId=" + movies + "&sortBy=Random&sortOrder=Descending&startIndex=0&limit=100&includeItemTypes=Movie&recursive=true")
	next := get("parentId=" + movies + "&sortBy=Random&sortOrder=Descending&startIndex=100&limit=100&includeItemTypes=Movie&recursive=true")
	if first.sort != frontend.SortRandom || first.offset != 0 || next.offset != 100 {
		t.Fatalf("first %+v next %+v: want the catalogue Random order at the app's offsets", first, next)
	}
	if first.scope == "" || first.scope != next.scope {
		t.Fatalf("pages of one listing have scopes %q and %q", first.scope, next.scope)
	}
	count := get("parentId=" + movies + "&sortBy=Random&sortOrder=Descending&startIndex=0&limit=0&includeItemTypes=Movie&recursive=true")
	if count.sort == frontend.SortRandom || count.scope != "" {
		t.Fatalf("count-only request started a shuffle: %+v", count)
	}
	other := get("parentId=" + shows + "&sortBy=Random&sortOrder=Descending&startIndex=0&limit=100&includeItemTypes=Series&recursive=true")
	flipped := get("parentId=" + movies + "&sortBy=Random&sortOrder=Ascending&startIndex=0&limit=100&includeItemTypes=Movie&recursive=true")
	if other.scope == first.scope || flipped.scope == first.scope {
		t.Fatal("another library or direction shares a listing's shuffle scope")
	}
}

func TestPluginViewSearchHintsStayScoped(t *testing.T) {
	globalSearched := false
	pluginQueried := ""
	exp := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{
				{ID: "1", LibraryID: 1, Name: "Movies", Type: "movie", Native: "movies"},
				{ID: "10", LibraryID: 10, Name: "Music", Type: "movie", KindKey: "album", PluginID: "field", Native: "music"},
			}, nil
		},
		SearchFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, term string, q frontend.ItemQuery) (frontend.SearchPage, error) {
			if q.SearchView == "10" && q.Filter.Query == "" {
				pluginQueried = term
			} else {
				globalSearched = true
			}
			return frontend.SearchPage{}, nil
		},
	}
	inst := mountJellyfinViewer(t, exp, frontend.Viewer{ID: 1, IsOwner: true})
	musicGUID, err := ids.GUID(ids.View, 10)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/Search/Hints?parentId="+musicGUID+"&searchTerm=bach", nil)
	req.Header.Set("X-Emby-Token", "grant")
	inst.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if globalSearched {
		t.Fatal("plugin library /Search/Hints fell through to global Search")
	}
	if pluginQueried != "bach" {
		t.Fatalf("plugin search term = %q, want bach", pluginQueried)
	}
}
