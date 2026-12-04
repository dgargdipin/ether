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

// Swiftfin asks for a season episode list with the SEASON id in the path:
// /Shows/{seasonId}/Episodes?seasonId={seasonId}. Jellyfin Web uses the
// series ID in the path and the season ID in the query.
func TestJellyfinEpisodesSeasonIDInPath(t *testing.T) {
	showKey := core.ShowKey(2316)
	seasonKey := core.SeasonKey(2316, 3)
	season := frontend.Title{Key: seasonKey, Type: "season", Title: "Season 3", ShowKey: showKey, Season: 3}
	ep := frontend.Title{Key: core.EpisodeKey(2316, 3, 1), Type: "episode", Title: "Gay Witch Hunt", ShowKey: showKey, ParentKey: seasonKey, Season: 3, Episode: 1}
	exp := frontendtest.Experience{
		ItemFunc: func(_ context.Context, r frontend.ItemRequest) (frontend.ItemDetail, error) {
			switch r.Key {
			case seasonKey:
				return frontend.ItemDetail{Title: season}, nil
			case showKey:
				return frontend.ItemDetail{Title: frontend.Title{Key: showKey, Type: "show", Title: "The Office"}}, nil
			}
			return frontend.ItemDetail{}, core.ErrNotFound
		},
		ChildrenFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, key frontend.RatingKey, q frontend.ItemQuery) (core.Page, error) {
			if (key == showKey && q.Season != nil && *q.Season == 3) || (key == seasonKey && q.Season == nil) {
				return core.Page{Items: []frontend.Title{ep}, Total: 1}, nil
			}
			return core.Page{}, nil
		},
	}
	inst, err := (Jellyfin{MachineID: "season-path"}).Mount(t.Context(), frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: 1}, nil
		}},
		Experience: exp,
		Themes:     &themeCache{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	sid := ids.RatingKeyGUID(seasonKey)
	for name, c := range map[string]struct {
		path   string
		client string
		want   bool
	}{
		"show in path":         {"/Shows/" + ids.RatingKeyGUID(showKey) + "/Episodes?seasonId=" + sid, "Jellyfin Web", true},
		"season in path":       {"/Shows/" + sid + "/Episodes?seasonId=" + sid, "Swiftfin", true},
		"season as parent":     {"/Items?ParentId=" + sid + "&IncludeItemTypes=Episode", "Jellyfin Web", true},
		"other show in path":   {"/Shows/" + ids.RatingKeyGUID(core.ShowKey(1396)) + "/Episodes?seasonId=" + sid, "Swiftfin", false},
		"other season in path": {"/Shows/" + ids.RatingKeyGUID(core.SeasonKey(2316, 2)) + "/Episodes?seasonId=" + sid, "Swiftfin", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, c.path, nil)
			r.Header.Set("Authorization", `MediaBrowser Client="`+c.client+`", Device="Test Device", DeviceId="test", Version="1.0", Token="grant"`)
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, r)
			var body struct {
				TotalRecordCount int
				Items            []struct{ ID string }
			}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
				t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
			}
			if c.want {
				if body.TotalRecordCount != 1 || len(body.Items) != 1 || body.Items[0].ID != ids.RatingKeyGUID(ep.Key) {
					t.Fatalf("expected episode %s, got %s", ids.RatingKeyGUID(ep.Key), w.Body.String())
				}
			} else if body.TotalRecordCount != 0 || len(body.Items) != 0 {
				t.Fatalf("expected an empty page, got %s", w.Body.String())
			}
		})
	}
}
