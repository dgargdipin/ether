package silo

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func TestSectionLayoutBundleAndRowReads(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	titles := []core.Title{{Key: core.MovieKey(10), Type: core.TypeMovie, Title: "Ten"}, {Key: core.MovieKey(11), Type: core.TypeMovie, Title: "Eleven"}}
	userDataCalls := 0
	exp := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", Name: "Movies", Type: core.TypeMovie}}, nil
		},
		RowsFunc: func(_ context.Context, q frontend.RowRequest) ([]frontend.Row, error) {
			if q.Placement == frontend.PlacementLibrary && q.ViewID != "1" {
				t.Fatalf("rows read for an unauthorized view: %+v", q)
			}
			return []frontend.Row{
				{ID: "recommend", Title: "Recommended", Kind: "trending", Items: titles},
				{ID: "recent", Title: "Recently Added", Purpose: frontend.RowRecentlyAdded, Items: titles},
			}, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			userDataCalls++
			return nil, nil
		},
	}
	inst, err := (Frontend{MachineID: "test"}).Mount(t.Context(), frontend.Host{
		Identity:   frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
		Experience: exp, LiveTV: frontendtest.NewCatchUpLive(),
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string, status int, out any) {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer viewer")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: status %d, want %d: %s", path, w.Code, status, w.Body)
		}
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatalf("%s: %v: %s", path, err, w.Body)
			}
		}
	}
	type section struct {
		ID      string
		Items   []map[string]any
		Limit   int  `json:"item_limit"`
		HasMore bool `json:"has_more"`
	}
	var layout struct {
		Sections []section
		Included []section `json:"included_sections"`
	}
	get("/api/v2/home/layout", 200, &layout)
	if len(layout.Sections) != 2 || layout.Included == nil || len(layout.Included) != 0 || layout.Sections[0].Items != nil || userDataCalls != 0 {
		t.Fatalf("layout-only response hydrated cards: %+v, calls %d", layout, userDataCalls)
	}
	get("/api/v2/home/layout?include_items=1&item_limit=1&poster_width=320", 200, &layout)
	if len(layout.Included) != 1 || len(layout.Included[0].Items) != 1 || !layout.Included[0].HasMore || layout.Sections[0].Limit != 2 {
		t.Fatalf("invalid inclusion or changed layout limit: %+v", layout)
	}
	var row section
	get("/api/v2/home/sections/recommend/items?item_limit=1&poster_width=320", 200, &row)
	if !reflect.DeepEqual(row, layout.Included[0]) {
		t.Fatalf("included row differs from direct read: %+v, %+v", layout.Included[0], row)
	}
	get("/api/v2/home/layout?include_items=1&item_limit=101", 422, nil)
	layout.Included = nil
	get("/api/v2/home/layout?include_items=1", 200, &layout)
	if len(layout.Included) != 1 || len(layout.Included[0].Items) != 2 || layout.Included[0].HasMore {
		t.Fatalf("uncapped retry did not return the whole row: %+v", layout)
	}
	get("/api/v2/home/layout?include_items=5", 422, nil)
	get("/api/v2/library/1/layout", 200, &layout)
	get("/api/v2/library/1/sections/recent/items", 200, &row)
	if row.ID != "recent" || len(row.Items) != 2 {
		t.Fatalf("library row: %+v", row)
	}
	get("/api/v2/library/2/layout", 404, nil)
	get("/api/v2/library/2/sections/recent/items", 404, nil)
	get("/api/v2/library/1/sections/missing/items", 404, nil)

	var libraries struct{ Items []struct{ ID string } }
	get("/api/v2/user/libraries", 200, &libraries)
	if len(libraries.Items) != 2 || libraries.Items[1].ID != catchUpLibraryWireID {
		t.Fatalf("Catch-up missing: %+v", libraries)
	}
	for _, library := range libraries.Items {
		if n, err := strconv.ParseInt(library.ID, 10, 32); err != nil || n <= 0 {
			t.Fatalf("unsafe library ID %q", library.ID)
		}
	}
	get("/api/v2/library/"+catchUpLibraryWireID+"/layout", 200, &layout)
	get("/api/v2/library/"+catchUpLibraryWireID+"/sections/catchup/items", 200, &row)
	get("/api/v2/catalog?library_id="+catchUpLibraryWireID, 200, nil)
	// Catch-up supports text search and rejects unsupported filters.
	get("/api/v2/catalog?library_id="+catchUpLibraryWireID+"&q=news", 200, nil)
	rules := `[{"match":"all","rules":[{"field":"genre","op":"is","value":["Drama"]}]}]`
	for _, filter := range []string{
		"genre=drama", "content_rating=PG", "year_min=2020", "year_max=2020",
		"name_prefix=b", "group=work", "groups=" + url.QueryEscape(rules),
	} {
		get("/api/v2/catalog?library_id="+catchUpLibraryWireID+"&"+filter, 501, nil)
	}
}

func TestProfileSectionPositionUsesSharedPin(t *testing.T) {
	position := 2
	page := frontend.RowPage{}
	bindings := map[string]frontend.RowOverride{"recent": {Hub: "library.recent.1"}}
	rows, err := replaceSectionPlacements(page, nil, bindings, nil, []sectionOverride{
		{SectionID: "recent", Position: &position},
	}, false)
	if err != nil || len(rows) != 1 || rows[0].Hub != "library.recent.1" ||
		rows[0].Placement.Mode != frontend.RowPlacementPinned || rows[0].Placement.Position != 3 {
		t.Fatalf("Silo position did not become a Recommendations pin: %+v, %v", rows, err)
	}
}

func TestLiveRowOpensWithoutBuildingHome(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	var asked []frontend.RowPurpose
	exp := frontendtest.Experience{
		RowsFunc: func(_ context.Context, q frontend.RowRequest) ([]frontend.Row, error) {
			asked = append(asked, q.Purpose)
			live := frontend.Row{ID: "live", Title: "On Now", Purpose: frontend.RowLive, Entries: []frontend.RowEntry{
				{Kind: frontend.RowEntryLiveChannel, LiveChannel: &frontend.RowLiveChannel{ID: "one", Name: "One"}},
			}}
			if q.Purpose == frontend.RowLive {
				return []frontend.Row{live}, nil
			}
			// Only the whole page knows this one.
			trending := live
			trending.ID = "live-trending"
			return []frontend.Row{live, trending}, nil
		},
	}
	inst, err := (Frontend{MachineID: "test"}).Mount(t.Context(), frontend.Host{
		Identity:   frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
		Experience: exp, LiveTV: frontendtest.NewCatchUpLive(),
	})
	if err != nil {
		t.Fatal(err)
	}
	open := func(id string) int {
		asked = nil
		r := httptest.NewRequest("GET", "/api/v2/catalog?source=section&scope=home&section_id="+id, nil)
		r.Header.Set("Authorization", "Bearer viewer")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w.Code
	}
	if code := open("live"); code != 200 || !reflect.DeepEqual(asked, []frontend.RowPurpose{frontend.RowLive}) {
		t.Fatalf("live row: status %d, reads %q", code, asked)
	}
	if code := open("live-trending"); code != 200 || !reflect.DeepEqual(asked, []frontend.RowPurpose{frontend.RowLive, ""}) {
		t.Fatalf("live row found on the whole page: status %d, reads %q", code, asked)
	}
}
