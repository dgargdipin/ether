package collections

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestArrAddWithDefaults(t *testing.T) {
	for _, kind := range []string{"radarr", "sonarr"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			row := config.ArrIntegration{Kind: kind, APIKey: "key", Mode: "full",
				ArrSyncSettings: config.ArrSyncSettings{RootFolder: "/media", QualityProfileID: 3, TagIDs: []int{8}, Monitor: "future", SeasonFolder: true},
			}
			title := core.Title{Type: core.MediaType(row.MediaType()), IDs: core.IDs{TMDB: 11, TVDB: 22}}
			var tagCreated bool
			base := "/api/v3/"
			handler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Header.Get("X-Api-Key") != row.APIKey {
					t.Error("wrong key")
				}
				switch r.Method + " " + r.URL.Path {
				case "GET " + base + row.Resource() + "/lookup":
					term := "tmdb:11"
					if kind == "sonarr" {
						term = "tvdb:22"
					}
					if r.URL.Query().Get("term") != term {
						t.Errorf("lookup term %s", r.URL.RawQuery)
					}
					_, _ = fmt.Fprint(w, `[{"id":0,"tmdbId":11,"tvdbId":22,"title":"Title","path":"/wrong/path"}]`)
				case "GET " + base + "tag":
					tags := `[]`
					if tagCreated {
						tags = `[{"id":2,"label":"ether"}]`
					}
					_, _ = fmt.Fprint(w, tags)
				case "POST " + base + "tag":
					if tagCreated {
						t.Error("duplicate tag")
					}
					tagCreated = true
					w.WriteHeader(201)
					_, _ = fmt.Fprint(w, `{"id":2,"label":"ether"}`)
				case "POST " + base + row.Resource():
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body["rootFolderPath"] != "/media" || body["qualityProfileId"] != float64(3) ||
						body["path"] != nil || !reflect.DeepEqual(body["tags"], []any{float64(8), float64(2)}) {
						t.Errorf("wrong defaults: %+v", body)
					}
					options := body["addOptions"].(map[string]any)
					if kind == "sonarr" {
						if options["monitor"] != "future" || options["searchForMissingEpisodes"] != true || body["seasonFolder"] != true {
							t.Errorf("wrong Sonarr defaults: %+v", body)
						}
					} else if options["searchForMovie"] != true {
						t.Errorf("wrong Radarr defaults: %+v", body)
					}
					w.WriteHeader(201)
					_, _ = fmt.Fprint(w, `{"id":12,"tmdbId":11,"tvdbId":22}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer handler.Close()
			row.URL = handler.URL
			for range 2 {
				if item, err := AddArrTitle(ctx, row, title); err != nil || item.ID != 12 {
					t.Fatalf("add: %+v, %v", item, err)
				}
			}
		})
	}
}

func TestArrSonarrSeasonPass(t *testing.T) {
	handler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/episode":
			if got := r.URL.Query().Get("seriesId"); got != "12" {
				t.Errorf("series id: %s", got)
			}
			_, _ = fmt.Fprint(w, `[{"id":3,"seasonNumber":1},{"id":4,"seasonNumber":2}]`)
		case "POST /api/v3/seasonpass":
			var body struct {
				Series []struct {
					ID      int
					Seasons []ArrSeason
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Series) != 1 || body.Series[0].ID != 12 || !reflect.DeepEqual(body.Series[0].Seasons, []ArrSeason{{Number: 1, Monitored: true}}) {
				t.Errorf("season pass: %+v, %v", body, err)
			}
			w.WriteHeader(202)
		case "PUT /api/v3/episode/monitor":
			var body struct {
				EpisodeIDs []int
				Monitored  bool
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !reflect.DeepEqual(body.EpisodeIDs, []int{3}) || !body.Monitored {
				t.Errorf("episode monitor: %+v, %v", body, err)
			}
			w.WriteHeader(200)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer handler.Close()
	row := config.ArrIntegration{URL: handler.URL, Kind: "sonarr", Mode: "full", APIKey: "key"}
	item := ArrItem{ID: 12, Seasons: []ArrSeason{{Number: 1}, {Number: 2}}}
	if err := SetArrSeason(context.Background(), row, item, 1, true); err != nil {
		t.Fatal(err)
	}
}
