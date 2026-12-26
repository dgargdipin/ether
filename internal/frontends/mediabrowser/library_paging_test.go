package mediabrowser

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func TestLibraryItemsStartIndex(t *testing.T) {
	for name, mount := range map[string]func(context.Context, frontend.Host) (frontend.Instance, error){
		"Jellyfin": Jellyfin{MachineID: "test"}.Mount,
		"Emby":     Emby{MachineID: "test"}.Mount,
	} {
		host := frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 2}, nil }}}
		var got frontend.ItemQuery
		var gotView string
		var readErr error
		host.Experience = frontendtest.Experience{LibraryItemsFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, id string, q frontend.ItemQuery) (frontend.Page, error) {
			got, gotView = q, id
			return frontend.Page{Total: 10100, TotalExact: true}, readErr
		}}
		inst, err := mount(context.Background(), host)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := ids.GUID(ids.View, 2)
		for _, tc := range []struct {
			name, query, view string
			offset, status    int
			seekOnly, noTotal bool
			err               error
		}{
			{name: "window", query: "ParentId=" + id, view: "2", offset: 10000, status: http.StatusOK},
			{name: "seek", query: "ParentId=" + id, view: "2", offset: 10050, seekOnly: true, status: http.StatusOK},
			{name: "no boundary", query: "ParentId=" + id, view: "2", offset: 10050, seekOnly: true, status: http.StatusOK, err: frontend.ErrLibraryPageUnavailable},
			{name: "root union", query: "Recursive=true&IncludeItemTypes=Movie,Series", offset: 10050, seekOnly: true, status: http.StatusOK},
			{name: "episode no total", query: "ParentId=" + id + "&Recursive=true&IncludeItemTypes=Episode&EnableTotalRecordCount=false", view: "2", offset: 10050, seekOnly: true, noTotal: true, status: http.StatusOK},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				got, gotView, readErr = frontend.ItemQuery{Offset: -1}, "", tc.err
				r := httptest.NewRequest("GET", fmt.Sprintf("/Items?%s&StartIndex=%d&Limit=50", tc.query, tc.offset), nil)
				r.Header.Set("X-Emby-Token", "grant")
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				if w.Code != tc.status {
					t.Fatalf("got HTTP %d, want %d: %s", w.Code, tc.status, w.Body.String())
				}
				if got.Offset != tc.offset || got.SeekOnly != tc.seekOnly || got.NoTotal != tc.noTotal || gotView != tc.view {
					t.Fatalf("unexpected query for view %q: %+v", gotView, got)
				}
			})
		}
	}
}
