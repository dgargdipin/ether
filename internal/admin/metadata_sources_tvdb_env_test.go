package admin_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tvdb"
)

func TestMetadataSourcesReportTVDBEnvKey(t *testing.T) {
	store := newStore(t, func(c *config.Config) { seededConfig(c); c.SetupComplete = true; c.Catalog.TVDBKey = "" })
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), MetadataSources: core.NewMetadataSources()})
	tvdbCard := func() (source string, enabled bool) {
		r := req("GET", "/ether/api/metadata/sources", "")
		r.Header.Set("X-Plex-Token", ownerToken)
		w := serve(h, r)
		if w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body.String())
		}
		var body struct {
			Sources []struct {
				ID         string   `json:"id"`
				KeySource  string   `json:"keySource"`
				MediaTypes []string `json:"mediaTypes"`
				Enabled    bool     `json:"enabled"`
			} `json:"sources"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		for _, s := range body.Sources {
			if s.ID == string(core.MetadataTVDB) {
				if len(s.MediaTypes) != 2 || s.MediaTypes[0] != "movie" || s.MediaTypes[1] != "show" {
					t.Fatalf("unexpected mediaTypes: %+v", s.MediaTypes)
				}
				return s.KeySource, s.Enabled
			}
		}
		t.Fatal("no TheTVDB card")
		return "", false
	}

	t.Setenv(tvdb.APIKeyEnv, "")
	if source, enabled := tvdbCard(); source != "none" || enabled {
		t.Fatalf("without a key: source %q enabled %v", source, enabled)
	}
	t.Setenv(tvdb.APIKeyEnv, "env-tvdb-key")
	if source, enabled := tvdbCard(); source != "environment" || !enabled {
		t.Fatalf("with ETHER_TVDB_API_KEY: source %q enabled %v", source, enabled)
	}
	if got := store.Get().Catalog.TVDBKey; got != "" {
		t.Fatalf("env key leaked into saved config: %q", got)
	}
}
