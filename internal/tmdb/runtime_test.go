package tmdb

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestBundledKeyLinker(t *testing.T) {
	if expected := os.Getenv("ETHER_TEST_BUNDLED_KEY"); expected != "" && ResolveKey(config.Catalog{}) != expected {
		t.Fatal("release linker did not set the bundled key")
	}
}

func TestRuntimeCredentialsAndLocale(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		key := r.URL.Query().Get("api_key")
		if key == "old" {
			if r.URL.Query().Get("language") != "en-US" {
				t.Error("old locale")
			}
		} else if r.Header.Get("Authorization") != "Bearer new.bearer.key" || r.URL.Query().Get("language") != "fr-CA" || key != "" {
			t.Error("mixed or stale runtime credentials")
		}
		w.Write([]byte(`{"id":1,"title":"Movie"}`))
	}))
	defer srv.Close()
	c := testClient(t, srv, "old")
	if _, err := c.MovieDetails(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	c.UpdateConfig(config.Catalog{TMDBKey: "new.bearer.key", Language: "fr-CA", Region: "CA"})
	if _, err := c.MovieDetails(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || c.Region() != "CA" {
		t.Fatal("config update reused stale cache")
	}
	c.UpdateConfig(config.Catalog{TMDBDisabled: true, TMDBKey: "new.bearer.key"})
	if c.HasKey() {
		t.Fatal("disabled TMDB continued using an API key")
	}
}

func TestEnvironmentKeyPrecedence(t *testing.T) {
	prev := BundledKey
	BundledKey = "bundled"
	t.Cleanup(func() { BundledKey = prev })
	owner := config.Catalog{TMDBKey: "owner"}

	t.Setenv(APIKeyEnv, "")
	if got := ResolveKey(owner); got != "owner" || KeySource(owner) != KeySourceOwner {
		t.Fatalf("without the env var: key %q source %q", got, KeySource(owner))
	}
	if got := ResolveKey(config.Catalog{}); got != "bundled" || KeySource(config.Catalog{}) != KeySourceBuiltIn {
		t.Fatalf("bundled fallback: key %q source %q", got, KeySource(config.Catalog{}))
	}

	t.Setenv(APIKeyEnv, "  from-env  ")
	if got := ResolveKey(owner); got != "from-env" {
		t.Fatalf("env key did not take precedence over the saved key: %q", got)
	}
	if KeySource(owner) != KeySourceEnvironment || KeySource(config.Catalog{}) != KeySourceEnvironment {
		t.Fatal("env key not reported as the key source")
	}
	if got := ResolveKey(config.Catalog{TMDBKey: "owner", TMDBDisabled: true}); got != "" {
		t.Fatalf("disabled TMDB used the env key: %q", got)
	}

	t.Setenv(APIKeyEnv, "   ")
	if got := ResolveKey(owner); got != "owner" {
		t.Fatalf("blank env var overrode the saved key: %q", got)
	}
}

func TestEnvironmentKeyReachesClient(t *testing.T) {
	t.Setenv(APIKeyEnv, "env-key")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api_key") != "env-key" {
			t.Error("client did not send the env key")
		}
		w.Write([]byte(`{"id":1,"title":"Movie"}`))
	}))
	defer srv.Close()
	c := NewFromConfig(config.Catalog{TMDBKey: "owner"}, slog.Default(), WithBaseURL(srv.URL))
	t.Cleanup(c.Close)
	if _, err := c.MovieDetails(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
}
