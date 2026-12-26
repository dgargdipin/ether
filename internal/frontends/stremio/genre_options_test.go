package stremio

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

// Stremio offers a genre picker only for a genre extra that lists its
// options: the aggregate movie catalogue lists its libraries' genres.
func TestManifestListsGenreOptions(t *testing.T) {
	host, _ := pluginLibraryHost()
	exp := host.Experience.(frontendtest.Experience)
	var asked []string
	exp.FacetsFunc = func(_ context.Context, _ *core.Viewer, _ core.Device, id, kind string) ([]core.FacetValue, error) {
		asked = append(asked, id+":"+kind)
		return []core.FacetValue{{Key: "Drama", Title: "Drama"}, {Key: "Action", Title: "Action"}}, nil
	}
	host.Experience = exp
	inst, err := (Frontend{}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/stremio/grant/manifest.json", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("manifest: %d %s", w.Code, w.Body.String())
	}
	var body struct {
		Catalogs []struct {
			ID    string
			Extra []struct {
				Name    string
				Options []string
			}
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range body.Catalogs {
		for _, e := range c.Extra {
			if e.Name != "genre" {
				continue
			}
			switch c.ID {
			case "ether-movies":
				if !slices.Equal(e.Options, []string{"Action", "Drama"}) {
					t.Fatalf("movie genre options %v", e.Options)
				}
				found = true
			default:
				// No catalogue library of this type: the extra is unchanged.
				if len(e.Options) != 0 {
					t.Fatalf("%s genre options %v", c.ID, e.Options)
				}
			}
		}
	}
	// Plugin libraries (Records, Books) are not asked for catalogue genres.
	if !found || !slices.Equal(asked, []string{"1:genre"}) {
		t.Fatalf("genre extra found=%v, facets asked %v", found, asked)
	}
}

var _ frontend.Experience = frontendtest.Experience{}
