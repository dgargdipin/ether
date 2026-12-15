package mediabrowser

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func TestBrowsePageCacheFollowsFreshness(t *testing.T) {
	name := "First"
	revoked := false
	var gen uint64
	experience := frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
		return frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "movie", Title: name}}, nil
	}}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		if revoked {
			return nil, errors.New("revoked")
		}
		return &frontend.Viewer{ID: 1}, nil
	}}
	inst, err := (Jellyfin{MachineID: "cache"}).Mount(context.Background(), frontend.Host{
		Identity: identity, Experience: experience,
		PageFreshness: func() frontend.PageFreshness { return frontend.PageFreshness{Catalog: gen} },
	})
	if err != nil {
		t.Fatal(err)
	}
	path := "/Items/" + ids.RatingKeyGUID(5)
	get := func(match string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-Emby-Token", "grant")
		if match != "" {
			r.Header.Set("If-None-Match", match)
		}
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	first := get("")
	if first.Code != 200 || !strings.Contains(first.Body.String(), "First") || first.Header().Get("ETag") != "" {
		t.Fatal(first.Code, first.Header().Get("ETag"), first.Body.String())
	}
	name = "Second"
	cached := get("")
	if cached.Code != 200 || !strings.Contains(cached.Body.String(), "First") {
		t.Fatal(cached.Code, cached.Body.String())
	}
	conditional := get(`"stale-validator"`)
	if conditional.Code != http.StatusOK || !strings.Contains(conditional.Body.String(), "First") || conditional.Header().Get("ETag") != "" {
		t.Fatal(conditional.Code, conditional.Body.String())
	}
	revoked = true
	if denied := get(""); denied.Code != http.StatusUnauthorized {
		t.Fatalf("revoked cached response: %d", denied.Code)
	}
	revoked = false
	gen++
	fresh := get("")
	if fresh.Code != 200 || !strings.Contains(fresh.Body.String(), "Second") {
		t.Fatal(fresh.Code, fresh.Body.String())
	}
}

type cachedDetailWarmSessions struct {
	baseSessions
	warmed chan frontend.RatingKey
}

func (s cachedDetailWarmSessions) WarmDetail(_ context.Context, req frontend.PlanRequest) bool {
	s.warmed <- req.Item
	return true
}

// Jellyfin Web fetches the detail page again right before Play. A cached copy
// must still start the play warm-up, without another catalogue read and
// without changing the response; pages the handler did not warm stay quiet.
func TestCachedDetailPageStillWarmsPlayback(t *testing.T) {
	var items atomic.Int64
	experience := frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
		items.Add(1)
		typ := frontend.TypeMovie
		if req.Key == 6 {
			typ = frontend.TypeShow
		}
		return frontend.ItemDetail{Title: frontend.Title{Key: req.Key, Type: typ, Title: "Cached"}}, nil
	}}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		return &frontend.Viewer{ID: 1}, nil
	}}
	sessions := cachedDetailWarmSessions{warmed: make(chan frontend.RatingKey, 8)}
	inst, err := (Jellyfin{MachineID: "cache-warm"}).Mount(context.Background(), frontend.Host{
		Identity: identity, Experience: experience, Sessions: sessions, Capabilities: frontendtest.Capabilities{},
		PageFreshness: func() frontend.PageFreshness { return frontend.PageFreshness{Catalog: 1} },
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func(key frontend.RatingKey) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/Items/"+ids.RatingKeyGUID(key), nil)
		r.Header.Set("X-Emby-Token", "grant")
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	expectWarm := func(want frontend.RatingKey) {
		t.Helper()
		select {
		case got := <-sessions.warmed:
			if got != want {
				t.Fatalf("warmed %d, want %d", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("detail warm-up for %d never started", want)
		}
	}
	first := get(5)
	if first.Code != http.StatusOK {
		t.Fatal(first.Code, first.Body.String())
	}
	expectWarm(5)
	cached := get(5)
	if cached.Code != http.StatusOK || cached.Body.String() != first.Body.String() || cached.Header().Get("Content-Type") != first.Header().Get("Content-Type") {
		t.Fatalf("cached detail changed: %d %q", cached.Code, cached.Body.String())
	}
	if n := items.Load(); n != 1 {
		t.Fatalf("cached detail read the catalogue again: %d item reads", n)
	}
	expectWarm(5)

	if show := get(6); show.Code != http.StatusOK {
		t.Fatal(show.Code, show.Body.String())
	}
	if show := get(6); show.Code != http.StatusOK {
		t.Fatal(show.Code, show.Body.String())
	}
	if n := items.Load(); n != 2 {
		t.Fatalf("show detail item reads = %d, want 2", n)
	}
	select {
	case got := <-sessions.warmed:
		t.Fatalf("series detail warmed %d", got)
	case <-time.After(100 * time.Millisecond):
	}
}
