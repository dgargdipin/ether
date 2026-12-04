package livetv

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/lru"
)

func TestTapRedirectReuseAndStaleFallback(t *testing.T) {
	var old, panel atomic.Int32
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Referer") != "" {
			t.Error("panel credentials crossed the redirect")
		}
		if r.URL.Path == "/old" && old.Add(1) > 2 {
			w.WriteHeader(http.StatusGone)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer edge.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer panel-only" {
			t.Error("missing panel authentication")
		}
		w.Header().Set("Cache-Control", "max-age=30")
		path := "/old"
		if panel.Add(1) == 2 {
			path = "/new"
		}
		http.Redirect(w, r, edge.URL+path, http.StatusFound)
	}))
	defer up.Close()
	s := testService(t, Options{HTTPClient: up.Client()})
	s.tapRedirects = lru.New(lru.Options[string, tapRedirect]{MaxEntries: 8})
	for _, wantPanel := range []int32{1, 1, 2, 2} {
		g := &inputGrant{origin: up.URL, headers: http.Header{"Authorization": {"Bearer panel-only"}}}
		ctx, cancel := context.WithCancel(t.Context())
		res, err := s.fetchTap(ctx, cancel, g, up.URL+"/stream", &http.Request{})
		if err != nil || res.StatusCode != http.StatusOK {
			cancel()
			t.Fatalf("open failed: %v, response %v", err, res)
		}
		res.Body.Close()
		cancel()
		if got := panel.Load(); got != wantPanel {
			t.Fatalf("panel requests = %d, want %d", got, wantPanel)
		}
	}
}
