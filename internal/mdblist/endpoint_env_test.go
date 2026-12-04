package mdblist

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestBaseURLEnvOverridesDefaultClient(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/mdblist/sync/watched" {
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("apikey") != "viewer-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"movies":[],"episodes":[]}`))
	}))
	defer srv.Close()

	t.Setenv(BaseURLEnv, srv.URL+"/mdblist/")

	var out struct {
		Movies []any `json:"movies"`
	}
	c := Client{}
	if err := c.request(context.Background(), http.MethodGet, "/sync/watched", "viewer-key", nil, nil, &out); err != nil {
		t.Fatalf("request via override: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}

	// Invalid env falls back to default.
	t.Setenv(BaseURLEnv, "http://api.mdblist.com?bad=1")
	if got := EffectiveBaseURL(); got != DefaultBaseURL {
		t.Fatalf("invalid fallback = %q, want %q", got, DefaultBaseURL)
	}
}
