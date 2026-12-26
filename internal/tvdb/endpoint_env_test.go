package tvdb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestBaseURLEnvOverridesTestAndSourceTraffic(t *testing.T) {
	var logins atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v4/login":
			logins.Add(1)
			var body struct {
				APIKey string `json:"apikey"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.APIKey == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"success","data":{"token":"tok-1"}}`))
		case "/v4/series/12345/extended":
			if r.Header.Get("Authorization") != "Bearer tok-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"success","data":{"id":12345,"name":"Example"}}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	t.Setenv(BaseURLEnv, srv.URL+"/v4/")

	// Admin Test endpoint uses override.
	if err := Test(context.Background(), "owner-tvdb-key"); err != nil {
		t.Fatalf("Test via override: %v", err)
	}

	// NewSource uses override for both owner key and environment key.
	t.Setenv(APIKeyEnv, "")
	client := NewSource(t.TempDir(), func() (string, string) { return ResolveKey(config.Catalog{TVDBKey: "owner-tvdb-key"}), "eng" })
	if _, err := client.fetchResponse(context.Background(), "/series/12345/extended"); err != nil {
		t.Fatalf("fetchResponse with owner key: %v", err)
	}

	t.Setenv(APIKeyEnv, "env-tvdb-key")
	envClient := NewSource(t.TempDir(), func() (string, string) { return ResolveKey(config.Catalog{}), "eng" })
	if _, err := envClient.fetchResponse(context.Background(), "/series/12345/extended"); err != nil {
		t.Fatalf("fetchResponse with env key: %v", err)
	}

	if logins.Load() != 3 {
		t.Fatalf("logins = %d, want 3", logins.Load())
	}
}

func TestEffectiveBaseURLFallbackWhenUnsetOrInvalid(t *testing.T) {
	t.Setenv(BaseURLEnv, "")
	if got := EffectiveBaseURL(); got != DefaultBaseURL {
		t.Fatalf("unset = %q, want %q", got, DefaultBaseURL)
	}
	t.Setenv(BaseURLEnv, "ftp://invalid.example/v4")
	if got := EffectiveBaseURL(); got != DefaultBaseURL {
		t.Fatalf("invalid = %q, want %q", got, DefaultBaseURL)
	}
}
