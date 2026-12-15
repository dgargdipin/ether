package silo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	_ "github.com/braedonsaunders/ether/internal/favorites" // Register the favorites tables read by PageUserData.
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	_ "github.com/braedonsaunders/ether/internal/notinterested" // Register the tables read by PageUserData.
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
	_ "github.com/braedonsaunders/ether/internal/watchlist" // Register the watchlist tables read by PageUserData.
)

type longSeasonProvider struct {
	catalog.TMDB
	episodes []tmdb.Episode
}

func (p longSeasonProvider) SeasonDetails(_ context.Context, _ int64, season int) (*tmdb.SeasonDetails, error) {
	if season != 3 {
		return nil, errors.New("unexpected season refresh")
	}
	return &tmdb.SeasonDetails{SeasonNumber: season, Name: "Season 3", AirDate: "2020-01-01", Episodes: p.episodes}, nil
}

func TestSeasonEpisodesPageInsteadOfRefusing(t *testing.T) {
	ctx := context.Background()
	viewer := &frontend.Viewer{ID: 7, IsOwner: true}
	show := core.ShowKey(91759)
	db := store.OpenTest(t)
	now := time.Now()
	provider := longSeasonProvider{episodes: make([]tmdb.Episode, 1100)}
	for i := range provider.episodes {
		provider.episodes[i] = tmdb.Episode{SeasonNumber: 3, EpisodeNumber: i + 1, Name: "Lo and Behold", AirDate: "2020-01-01"}
	}
	c, err := catalog.New(db, provider, config.Catalog{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer c.WaitRefreshes()
	parent := core.Title{Key: show, IDs: core.IDs{TMDB: 91759}, Type: core.TypeShow, Title: "Long-running show"}
	if err := c.UpsertDetailedTitle(ctx, parent); err != nil {
		t.Fatal(err)
	}
	service := experience.NewDirectService(experience.ServiceDeps{
		NoProviderWait: func(ctx context.Context) context.Context { return catalog.WithReadWaitBudget(ctx, 0) },
		State:          state.New(db, state.Options{}),
		Active:         func(context.Context, int64) (*core.User, error) { return viewer, nil },
		Get:            func(context.Context, *core.User, core.RatingKey) (*core.Title, error) { return &parent, nil },
		SeasonEpisodes: func(ctx context.Context, _ *core.User, key core.RatingKey, season, offset, limit int) (core.Page, bool, error) {
			page, err := c.SeasonEpisodePage(ctx, key, season, offset, limit)
			return page, true, err
		},
		Visibility: experience.Visibility{
			SectionFor: func(core.MediaType) (int, bool) { return 1, true },
			GetTitle:   func(context.Context, core.RatingKey) (*core.Title, error) { return &parent, nil },
		},
	})
	var artworkBatches []int
	grants := pageImageSigner{sign: func(_ context.Context, req frontend.ImagePageRequest) ([]frontend.ImageBatchItem, error) {
		artworkBatches = append(artworkBatches, len(req.Titles))
		return nil, nil
	}}
	exp := frontendtest.Experience{ChildrenFunc: service.Children, UserDataFunc: func(ctx context.Context, v *frontend.Viewer, keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
		data, err := service.UserData(ctx, v, keys)
		if err != nil {
			t.Errorf("watch data: %v", err)
		}
		return data, err
	}}
	inst, err := (Frontend{MachineID: "test"}).Mount(ctx, frontend.Host{
		Identity:    testDeviceIdentity(frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, viewer),
		Experience:  exp,
		ImageGrants: grants,
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(raw string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, raw, nil)
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	type collection struct {
		Items []struct {
			Season  int `json:"season_number"`
			Episode int `json:"episode_number"`
		} `json:"items"`
		Page *struct {
			More   bool   `json:"has_more"`
			Cursor string `json:"next_cursor"`
		} `json:"page"`
	}
	read := func(t *testing.T, path string) collection {
		t.Helper()
		w := call(path)
		var body collection
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("season response %d: %s", w.Code, w.Body.String())
		}
		return body
	}
	for i, count := range []int{60, 150, 1100} {
		season := i + 1
		// Leave the longest season cold to exercise the synchronous mirror fill.
		if season < 3 {
			if err := c.UpsertDetailedTitle(ctx, core.Title{
				Key: core.SeasonKey(91759, season), ShowKey: show, Type: core.TypeSeason,
				Season: season, ChildCount: count, Title: fmt.Sprintf("Season %d", season),
			}); err != nil {
				t.Fatal(err)
			}
			for episode := 1; episode <= count; episode++ {
				_, err := db.Exec(`INSERT INTO catalog_titles(key,type,show_key,show_tmdb,season,episode,title,released_ts,adult,detail,detail_at) VALUES(?,'episode',?,?,?,?,?,?,0,1,?)`,
					core.EpisodeKey(91759, season, episode), show, 91759, season, episode, "Lo and Behold", now.Add(-time.Hour).Unix(), now.Unix())
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			path := fmt.Sprintf("/api/v2/catalog/series/%s/seasons/%d/episodes", ids.RatingKeyGUID(show), season)
			artworkBatches = nil
			first := read(t, path)
			if len(artworkBatches) != 1 || artworkBatches[0] != count {
				t.Errorf("default response signed artwork in batches %v, want [%d]", artworkBatches, count)
			}
			if len(first.Items) != count || first.Page != nil {
				t.Errorf("default response contains %d/%d episodes, page %+v", len(first.Items), count, first.Page)
			}
			for i, item := range first.Items {
				if item.Season != season || item.Episode != i+1 {
					t.Fatalf("unexpected item %+v at %d", item, i)
				}
			}
			paged := read(t, path+"?limit=50")
			if len(paged.Items) != 50 || paged.Page == nil || !paged.Page.More || paged.Page.Cursor == "" {
				t.Fatalf("explicit page contains %d items, page %+v", len(paged.Items), paged.Page)
			}
			next := read(t, path+"?cursor="+paged.Page.Cursor)
			if len(next.Items) != min(count-50, 50) || next.Items[0].Episode != 51 {
				t.Fatalf("incorrect cursor continuation: %+v", next)
			}
			if count == 1100 {
				last := read(t, path+"?cursor=1000&limit=100")
				if len(last.Items) != 100 || last.Items[99].Episode != 1100 || last.Page == nil || last.Page.More {
					t.Fatalf("incorrect last page: %+v", last)
				}
			}
			for _, query := range []string{"?limit=1000", "?cursor=nope"} {
				if w := call(path + query); w.Code != 400 {
					t.Errorf("%s returned %d", query, w.Code)
				}
			}
		})
	}
}

func TestSeasonPageNeverSubstitutesAnotherSeason(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	show := frontend.RatingKey(core.ShowKey(91759))
	id := ids.RatingKeyGUID(show)
	mount := func(t *testing.T, children frontendtest.Experience) http.Handler {
		t.Helper()
		inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{
			Identity:   testDeviceIdentity(frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, viewer),
			Experience: children,
		})
		if err != nil {
			t.Fatal(err)
		}
		return inst.Handler()
	}
	call := func(h http.Handler, raw string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, raw, nil)
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	foreign := mount(t, frontendtest.Experience{ChildrenFunc: func(context.Context, *frontend.Viewer, frontend.Device, frontend.RatingKey, frontend.ItemQuery) (core.Page, error) {
		return core.Page{Items: []core.Title{{Key: core.EpisodeKey(91759, 11, 1), Type: core.TypeEpisode, Season: 11, Episode: 1, Title: "Later"}}, Total: 102}, nil
	}})
	wrong := call(foreign, "/api/v2/catalog/series/"+id+"/seasons/1/episodes")
	if wrong.Code != 200 || !strings.Contains(wrong.Body.String(), `"items":[]`) || strings.Contains(wrong.Body.String(), "Later") {
		t.Fatalf("foreign season %d %s", wrong.Code, wrong.Body.String())
	}
	failed := mount(t, frontendtest.Experience{ChildrenFunc: func(context.Context, *frontend.Viewer, frontend.Device, frontend.RatingKey, frontend.ItemQuery) (core.Page, error) {
		return core.Page{}, errors.New("season unavailable")
	}})
	down := call(failed, "/api/v2/catalog/series/"+id+"/seasons/1/episodes")
	if down.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed season %d %s", down.Code, down.Body.String())
	}

	for _, tc := range []struct {
		path string
		key  core.RatingKey
	}{
		{"/seasons", show},
		{"/seasons/1/episodes", core.SeasonKey(91759, 1)},
	} {
		t.Run(tc.path, func(t *testing.T) {
			loading := mount(t, frontendtest.Experience{ChildrenFunc: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, parent frontend.RatingKey, _ frontend.ItemQuery) (core.Page, error) {
				if parent != show || !core.ColdDetail(ctx, tc.key) {
					t.Errorf("cold hierarchy read: parent %v, detail %v", parent, tc.key)
				}
				core.ReportDetailPending(ctx, tc.key, "episodes")
				return core.Page{}, nil
			}})
			w := call(loading, "/api/v2/catalog/series/"+id+tc.path)
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
				t.Fatalf("pending hierarchy page: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestSeasonEpisodeCountAndStills(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	show := frontend.RatingKey(core.ShowKey(91759))
	season := core.Title{Key: core.SeasonKey(91759, 1), Type: core.TypeSeason, Season: 1, Title: "Season 1", ChildCount: 7, LeafCount: 0}
	episode := core.Title{Key: core.EpisodeKey(91759, 1, 1), Type: core.TypeEpisode, Season: 1, Episode: 1, Title: "Street", StillPath: "/still.jpg"}
	exp := frontendtest.Experience{ChildrenFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, _ frontend.RatingKey, q frontend.ItemQuery) (core.Page, error) {
		if q.Season != nil {
			return core.Page{Items: []core.Title{episode}, Total: 1}, nil
		}
		return core.Page{Items: []core.Title{season}, Total: 1}, nil
	}, UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
		return map[frontend.RatingKey]frontend.WatchStatus{}, nil
	}}
	grants := pageImageSigner{sign: func(_ context.Context, req frontend.ImagePageRequest) ([]frontend.ImageBatchItem, error) {
		if len(req.Titles) != 1 || req.Titles[0].Key != episode.Key {
			return nil, nil
		}
		for _, kind := range req.Kinds {
			if kind == frontend.ImageStill {
				return []frontend.ImageBatchItem{{Item: episode.Key, Authoritative: true, Images: []frontend.GrantedImage{{Image: frontend.Image{Kind: frontend.ImageStill, Path: "/still.jpg"}, Secret: "still-token"}}}}, nil
			}
		}
		t.Fatal("episode card did not request a still")
		return nil, nil
	}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity:    testDeviceIdentity(frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, viewer),
		Experience:  exp,
		ImageGrants: grants,
	})
	if err != nil {
		t.Fatal(err)
	}
	id := ids.RatingKeyGUID(show)
	call := func(raw string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, raw, nil)
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	seasons := call("/api/v2/catalog/series/" + id + "/seasons")
	if seasons.Code != 200 || !strings.Contains(seasons.Body.String(), `"episode_count":7`) {
		t.Fatalf("seasons %d %s", seasons.Code, seasons.Body.String())
	}
	episodes := call("/api/v2/catalog/series/" + id + "/seasons/1/episodes")
	if episodes.Code != 200 || !strings.Contains(episodes.Body.String(), `"still_url":"/api/v2/images/still-token"`) || !strings.Contains(episodes.Body.String(), `"poster_url":"/api/v2/images/still-token"`) || !strings.Contains(episodes.Body.String(), `"poster_is_episode_still":true`) {
		t.Fatalf("episodes %d %s", episodes.Code, episodes.Body.String())
	}
}

func TestSiloYearIsNotTheTheatricalDateAdded(t *testing.T) {
	item := titleDTO(frontend.Title{
		Key: core.MovieKey(289), Type: "movie", Title: "Casablanca", Year: 1942,
		Released: time.Date(1943, 1, 15, 0, 0, 0, 0, time.UTC),
	}, frontend.WatchStatus{})
	if item["year"] != 1942 || item["release_date"] != "1943-01-15" {
		t.Fatalf("year %v release %v", item["year"], item["release_date"])
	}
}
