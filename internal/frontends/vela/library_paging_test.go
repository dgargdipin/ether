package vela

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func TestLibraryItemsContinuation(t *testing.T) {
	all := make([]frontend.Title, 10100)
	for k := range all {
		all[k] = frontend.Title{Key: core.MovieKey(int64(k + 1)), Type: frontend.TypeMovie, Title: "Movie"}
	}
	last := -1
	blocked := false
	exp := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", Name: "Movies", Type: frontend.TypeMovie}}, nil
		},
		LibraryItemsFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, _ string, q frontend.ItemQuery) (frontend.Page, error) {
			if q.Offset > 10000 {
				if !q.IndexedOnly || q.After != core.MovieKey(int64(q.Offset)) {
					t.Fatalf("deep query lost its boundary: %+v", q)
				}
				if blocked {
					return frontend.Page{}, frontend.ErrNotAvailable
				}
			}
			if q.Limit >= 50 {
				last = q.Offset
			}
			return frontend.Page{Items: all[last:min(last+q.Limit, len(all))], Total: len(all), TotalExact: true}, nil
		},
	}
	seal, err := encryption(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	i := &instance{seal: seal, host: frontend.Host{Identity: identityFake{}, Experience: exp}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /vela/v0/libraries/{id}/items", i.libraryItems)
	f := jumpFixture{handler: mux}
	const base = "/vela/v0/libraries/1/items?limit=50&sort=title"
	path := base
	var crossing string
	for offset := 0; offset < len(all); offset += 50 {
		if offset == 10000 {
			crossing = path
		}
		status, out := f.get(t, path)
		if status != 200 {
			t.Fatalf("expected offset %d: HTTP %d code=%v last reader offset=%d", offset, status, problemCode(out), last)
		}
		if last != offset || len(out["items"].([]any)) != 50 {
			t.Fatalf("expected full page at %d, got offset %d", offset, last)
		}
		if offset+50 < len(all) {
			cursor, _ := out["nextCursor"].(string)
			if cursor == "" {
				t.Fatalf("missing cursor at %d", offset)
			}
			path = base + "&cursor=" + url.QueryEscape(cursor)
		} else if out["nextCursor"] != nil || out["continuation"] != "exhausted" {
			t.Fatalf("expected the final page to end the listing: %v", out["continuation"])
		}
	}
	blocked = true
	status, out := f.get(t, crossing)
	if status != http.StatusOK || out["nextCursor"] != nil || out["continuation"] != "exhausted" {
		t.Fatalf("issued a deep cursor despite the rejected indexed read: HTTP %d %v", status, out)
	}
}
