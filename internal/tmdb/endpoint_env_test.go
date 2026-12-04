package tmdb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestBaseURLEnvOverridesAllKeySourcesAndTestClient(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/proxy/3/configuration" {
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"images":{"secure_base_url":"https://image.tmdb.org/t/p/"}}`))
	}))
	defer srv.Close()

	prevBundled := BundledKey
	t.Cleanup(func() { BundledKey = prevBundled })

	t.Setenv(BaseURLEnv, srv.URL+"/proxy/3/")

	// 1. Direct test client (tmdb.New).
	c := New("owner-test-key", nil)
	if _, err := c.Configuration(context.Background()); err != nil {
		t.Fatalf("New Configuration via override: %v", err)
	}

	// 2. Bundled key.
	BundledKey = "bundled-key"
	t.Setenv(APIKeyEnv, "")
	cBundled := NewFromConfig(config.Catalog{}, nil)
	if _, err := cBundled.Configuration(context.Background()); err != nil {
		t.Fatalf("Bundled Configuration via override: %v", err)
	}

	// 3. Owner key.
	BundledKey = ""
	cOwner := NewFromConfig(config.Catalog{TMDBKey: "owner-key"}, nil)
	if _, err := cOwner.Configuration(context.Background()); err != nil {
		t.Fatalf("Owner Configuration via override: %v", err)
	}

	// 4. Environment key.
	t.Setenv(APIKeyEnv, "env-key")
	cEnv := NewFromConfig(config.Catalog{}, nil)
	if _, err := cEnv.Configuration(context.Background()); err != nil {
		t.Fatalf("Env Configuration via override: %v", err)
	}

	if hits.Load() != 4 {
		t.Fatalf("hits = %d, want 4", hits.Load())
	}

	// Explicit WithBaseURL still takes precedence for tests.
	cExplicit := New("k", nil, WithBaseURL("http://explicit.invalid/3/"))
	if cExplicit.opts.baseURL != "http://explicit.invalid/3" {
		t.Fatalf("explicit baseURL = %q", cExplicit.opts.baseURL)
	}
}

func TestEffectiveBaseURLFallbackWhenUnsetOrInvalid(t *testing.T) {
	t.Setenv(BaseURLEnv, "")
	if got := EffectiveBaseURL(); got != DefaultBaseURL {
		t.Fatalf("unset = %q, want %q", got, DefaultBaseURL)
	}
	t.Setenv(BaseURLEnv, "https://user:pass@proxy.invalid/3")
	if got := EffectiveBaseURL(); got != DefaultBaseURL {
		t.Fatalf("invalid = %q, want %q", got, DefaultBaseURL)
	}
}
