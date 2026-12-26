package admin_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tvdb"
)

// A build's TheTVDB key makes TheTVDB available without turning it on, and
// its value never appears in a console response.
func TestMetadataSourcesReportBundledTVDBKey(t *testing.T) {
	const bundled = "bundled-tvdb-value-never-shown"
	prev := tvdb.BundledKey
	tvdb.BundledKey = bundled
	t.Cleanup(func() { tvdb.BundledKey = prev })
	t.Setenv(tvdb.APIKeyEnv, "")
	t.Setenv(tvdb.DefaultAPIKeyEnv, "")

	store := newStore(t, func(c *config.Config) { seededConfig(c); c.SetupComplete = true; c.Catalog.TVDBKey = "" })
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), MetadataSources: core.NewMetadataSources()})
	call := func(method, path, body string) string {
		t.Helper()
		r := req(method, path, body)
		r.Header.Set("X-Plex-Token", ownerToken)
		w := serve(h, r)
		if w.Code != http.StatusOK {
			t.Fatal(method, path, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), bundled) {
			t.Fatalf("%s %s exposed the bundled key", method, path)
		}
		return w.Body.String()
	}
	card := func() (source string, enabled, hasDefault bool) {
		var body struct {
			Sources []struct {
				ID         string `json:"id"`
				KeySource  string `json:"keySource"`
				Enabled    bool   `json:"enabled"`
				HasDefault bool   `json:"hasDefault"`
				Bundled    bool   `json:"bundled"`
			} `json:"sources"`
		}
		if err := json.Unmarshal([]byte(call("GET", "/ether/api/metadata/sources", "")), &body); err != nil {
			t.Fatal(err)
		}
		for _, s := range body.Sources {
			if s.ID == string(core.MetadataTVDB) {
				if !s.Bundled {
					t.Fatal("the TheTVDB card did not report the build's key")
				}
				return s.KeySource, s.Enabled, s.HasDefault
			}
		}
		t.Fatal("no TheTVDB card")
		return "", false, false
	}

	if source, enabled, hasDefault := card(); source != tvdb.KeySourceBuiltIn || enabled || hasDefault {
		t.Fatalf("existing server: source %q enabled %v hasDefault %v; want built-in, off, switchable", source, enabled, hasDefault)
	}
	call("GET", "/ether/api/config", "")
	call("GET", "/ether/api/config/catalog", "")

	call("PATCH", "/ether/api/config/catalog", `{"tvdbBuiltIn":true}`)
	if source, enabled, _ := card(); source != tvdb.KeySourceBuiltIn || !enabled {
		t.Fatalf("after turning TheTVDB on: source %q enabled %v", source, enabled)
	}
	if got := store.Get().Catalog; got.TVDBKey != "" || !got.TVDBBuiltIn {
		t.Fatalf("turning TheTVDB on saved %+v", got)
	}
	call("GET", "/ether/api/config", "")

	call("PATCH", "/ether/api/config/catalog", `{"tvdbDisabled":true}`)
	if _, enabled, _ := card(); enabled {
		t.Fatal("TheTVDB stayed on after the owner turned it off")
	}
}
