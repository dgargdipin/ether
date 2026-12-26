package admin_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestMetadataSourcesReportCustomEndpoints(t *testing.T) {
	store := newStore(t, func(c *config.Config) { seededConfig(c); c.SetupComplete = true })
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), MetadataSources: core.NewMetadataSources()})

	fetch := func() map[string]config.MetadataEndpointOverride {
		r := req("GET", "/ether/api/metadata/sources", "")
		r.Header.Set("X-Plex-Token", ownerToken)
		w := serve(h, r)
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		var body struct {
			Endpoints map[string]config.MetadataEndpointOverride `json:"endpoints"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.Endpoints
	}

	t.Setenv(config.TMDBBaseURLEnv, "")
	t.Setenv(config.TVDBBaseURLEnv, "")
	t.Setenv(config.FanartBaseURLEnv, "")
	t.Setenv(config.MDBListBaseURLEnv, "")
	t.Setenv(config.CinemetaURLEnv, "")
	if got := fetch(); len(got) != 0 {
		t.Fatalf("without overrides: got %+v, want empty", got)
	}

	t.Setenv(config.TMDBBaseURLEnv, "http://tmdb-cache.metadata.svc.cluster.local:8080/3/")
	t.Setenv(config.TVDBBaseURLEnv, "ftp://bad.example/v4")
	t.Setenv(config.MDBListBaseURLEnv, "https://mdblist.internal.example")
	t.Setenv(config.CinemetaURLEnv, "http://10.42.0.9:7000")

	got := fetch()
	if len(got) != 3 {
		t.Fatalf("with overrides: got %+v, want 3 valid entries", got)
	}
	if got["tmdb"].Variable != config.TMDBBaseURLEnv || got["tmdb"].URL != "http://tmdb-cache.metadata.svc.cluster.local:8080/3" {
		t.Fatalf("unexpected tmdb: %+v", got["tmdb"])
	}
	if got["mdblist"].Variable != config.MDBListBaseURLEnv || got["mdblist"].URL != "https://mdblist.internal.example" {
		t.Fatalf("unexpected mdblist: %+v", got["mdblist"])
	}
	if got["cinemeta"].Variable != config.CinemetaURLEnv || got["cinemeta"].URL != "http://10.42.0.9:7000" {
		t.Fatalf("unexpected cinemeta: %+v", got["cinemeta"])
	}
}
