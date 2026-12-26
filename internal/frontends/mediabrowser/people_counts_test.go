package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// A plugin performer whose scenes a plugin library lists as movies gets a
// MovieCount, so Jellyfin Web and Emby build her Movies section; a plugin
// person with no movies or shows gets no count, even when a books library
// projects their books as movies internally.
func TestPluginPersonDetailCountsTheirMovies(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	performer := frontend.PluginPersonID("Toa Kiyomiya")
	author := frontend.PluginPersonID("Some Author")
	for _, tc := range []struct {
		name      string
		person    int64
		wantMovie any
	}{
		{"performer", performer, float64(27)},
		{"author", author, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			personID, _ := ids.GUID(ids.User, 77)
			detail := frontend.PersonDetail{ID: personID, Name: tc.name, TMDB: tc.person}
			exp := personDetailExperience{
				peopleExperience: peopleExperience{Experience: frontendtest.Experience{
					LibraryItemsFunc: func(_ context.Context, _ *core.Viewer, _ core.Device, _ string, q frontend.ItemQuery) (core.Page, error) {
						if !q.SuppressExpand {
							t.Error("counting a person's works started a remote expansion")
						}
						movies := len(q.Types) == 1 && q.Types[0] == frontend.TypeMovie
						switch {
						case q.Filter.Person == performer && movies:
							return core.Page{Total: 27}, nil
						case q.Filter.Person == author && movies && !q.MediaBrowserTypes:
							// A books library projects its items as movies; only
							// MediaBrowserTypes keeps them out of a Movie query.
							return core.Page{Total: 12}, nil
						}
						return core.Page{}, nil
					},
				}},
				detail: detail,
			}
			ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
			inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Experience: exp, ImageGrants: &batchPersonGrantsFake{}})
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodGet, "/Items/"+personID, nil)
			r.Header.Set("X-Emby-Token", "grant")
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			var dto map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
				t.Fatal(err)
			}
			if dto["MovieCount"] != tc.wantMovie {
				t.Fatalf("MovieCount = %v, want %v", dto["MovieCount"], tc.wantMovie)
			}
			if _, ok := dto["SeriesCount"]; ok {
				t.Fatalf("SeriesCount set with no shows: %v", dto["SeriesCount"])
			}
		})
	}
}
