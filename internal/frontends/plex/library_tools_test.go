package plex

import (
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestTracearrSkipsGeneratedCatalogue(t *testing.T) {
	f := newFixture(func(d *testServerDeps) {
		d.Sections = []Section{
			{ID: 1, Type: frontend.TypeMovie, GeneratedCatalogue: true},
			{ID: 2, Type: frontend.TypeShow, GeneratedCatalogue: true},
			{ID: 3, LibraryID: 3, Type: frontend.TypeShow, Title: "Custom TV"},
		}
	})
	defer f.srv.Close()

	for _, product := range []string{"tRaCeArR", "Tautulli", "Kometa", "Plex Meta Manager", "PlexAPI", "Plex Web"} {
		t.Run(product, func(t *testing.T) {
			tracearr := product == "tRaCeArR"
			for _, path := range []string{"/library/sections", "/media/providers"} {
				r := f.get(t, path, "X-Plex-Product", product)
				body := r.Body.String()
				if r.Code != http.StatusOK || !strings.Contains(body, "Custom TV") ||
					strings.Contains(body, "TV Shows") == tracearr || strings.Contains(body, "Movies") == tracearr {
					t.Fatalf("%s returned %d: %s", path, r.Code, body)
				}
			}
			want := http.StatusOK
			if tracearr {
				want = http.StatusNotFound
			}
			for _, path := range []string{"/library/sections/2", "/library/sections/2/allLeaves", "/hubs/sections/2"} {
				r := f.get(t, path, "X-Plex-Product", product)
				if r.Code != want {
					t.Fatalf("%s returned %d, want %d: %s", path, r.Code, want, r.Body)
				}
			}
		})
	}
	for _, path := range []string{
		"/library/sections/3", "/status/sessions", "/status/sessions/history/all", "/accounts",
		"/library/metadata/" + alien.Key.String(), "/library/metadata/" + alien.Key.String() + "/thumb",
	} {
		r := f.get(t, path, "X-Plex-Product", "Tracearr")
		if r.Code != http.StatusOK {
			t.Errorf("%s returned %d: %s", path, r.Code, r.Body)
		}
	}
}
