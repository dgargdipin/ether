package admin_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/fanart"
)

func TestMetadataSourcesReportFanartAndEnvLock(t *testing.T) {
	t.Setenv(fanart.APIKeyEnv, "")
	store := newStore(t, func(c *config.Config) {
		seededConfig(c)
		c.SetupComplete = true
		c.Catalog.FanartKey = "saved-fanart-secret"
	})
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), MetadataSources: core.NewMetadataSources()})

	fetchCard := func() (keySource string, enabled, movies, shows bool) {
		t.Helper()
		r := req("GET", "/ether/api/metadata/sources", "")
		r.Header.Set("X-Plex-Token", ownerToken)
		w := serve(h, r)
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		var body struct {
			Sources []struct {
				ID        string `json:"id"`
				KeySource string `json:"keySource"`
				Enabled   bool   `json:"enabled"`
				Movies    bool   `json:"movies"`
				Shows     bool   `json:"shows"`
			} `json:"sources"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		for _, s := range body.Sources {
			if s.ID == string(core.MetadataFanart) {
				return s.KeySource, s.Enabled, s.Movies, s.Shows
			}
		}
		t.Fatalf("missing fanart card in %+v", body.Sources)
		return "", false, false, false
	}

	ks, en, mv, sh := fetchCard()
	if ks != fanart.KeySourceOwner || !en || mv || sh {
		t.Fatalf("owner key card = (%q, %v, %v, %v), want (owner, true, false, false)", ks, en, mv, sh)
	}

	// Config GET must redact fanartKey.
	r := req("GET", "/ether/api/config", "")
	r.Header.Set("X-Plex-Token", ownerToken)
	w := serve(h, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET config status %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "saved-fanart-secret") {
		t.Fatalf("GET /ether/api/config leaked fanartKey")
	}

	// Environment key overrides owner key and locks edits.
	t.Setenv(fanart.APIKeyEnv, "env-fanart-key")
	ks, en, _, _ = fetchCard()
	if ks != fanart.KeySourceEnvironment || !en {
		t.Fatalf("env key card = (%q, %v), want (environment, true)", ks, en)
	}
	put := req("PUT", "/ether/api/config/catalog", `{"fanartKey":"new-key"}`)
	put.Header.Set("X-Plex-Token", ownerToken)
	pw := serve(h, put)
	if pw.Code == http.StatusOK {
		t.Fatalf("expected PUT catalog with env-locked fanartKey to be rejected")
	}
	if got := store.Get().Catalog.FanartKey; got != "saved-fanart-secret" {
		t.Fatalf("saved fanartKey mutated under env lock: %q", got)
	}
}

func TestHandleTestFanart(t *testing.T) {
	t.Setenv(fanart.APIKeyEnv, "")
	var gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("client-key")
		if gotKey != "good-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"name":"The Matrix"}`))
	}))
	defer srv.Close()
	t.Setenv(config.FanartBaseURLEnv, srv.URL)

	store := newStore(t, func(c *config.Config) {
		seededConfig(c)
		c.SetupComplete = true
		c.Catalog.FanartKey = "good-key"
	})
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), MetadataSources: core.NewMetadataSources()})

	r := req("POST", "/ether/api/test/fanart", `{}`)
	r.Header.Set("X-Plex-Token", ownerToken)
	w := serve(h, r)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /test/fanart status %d: %s", w.Code, w.Body.String())
	}
	if gotKey != "good-key" {
		t.Fatalf("got client-key=%q, want good-key", gotKey)
	}
	if !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("expected ok:true, got %s", w.Body.String())
	}
}
