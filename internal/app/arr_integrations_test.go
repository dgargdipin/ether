package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestArrLibrarySync(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, title := range []core.Title{
		{Key: core.MovieKey(101), Type: core.TypeMovie, IDs: core.IDs{TMDB: 101}, Title: "First movie"},
		{Key: core.MovieKey(102), Type: core.TypeMovie, IDs: core.IDs{TMDB: 102}, Title: "Second movie"},
		{Key: core.MovieKey(103), Type: core.TypeMovie, IDs: core.IDs{TMDB: 103}, Title: "Third movie"},
		{Key: core.ShowKey(201), Type: core.TypeShow, IDs: core.IDs{TMDB: 201, TVDB: 810}, Title: "First show"},
		{Key: core.ShowKey(202), Type: core.TypeShow, IDs: core.IDs{TMDB: 202, IMDB: "tt0000202"}, Title: "Second show"},
		{Key: core.ShowKey(203), Type: core.TypeShow, IDs: core.IDs{TMDB: 203}, Title: "Third show"},
	} {
		title.Released = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := cat.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
	}
	libs, err := libraries.New(ctx, db, libraries.Options{})
	if err != nil {
		t.Fatal(err)
	}
	cols, err := collections.New(db, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg, db: db, catalog: cat, collections: cols, libraries: libs}
	var interrupt atomic.Bool
	a.wireCatalogueSourcesWithArr(arrCatalogueOptions{
		deadline: func(ctx context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
			if interrupt.Load() {
				work, cancel := context.WithCancel(ctx)
				return cancelledArrDeadline{Context: work, cancel: cancel}, cancel
			}
			return context.WithTimeout(ctx, budget)
		},
		resolve: func(ctx context.Context, row config.ArrIntegration, items []collections.ArrItem) (collections.CatalogueSync, error) {
			if deadline, ok := ctx.(cancelledArrDeadline); ok && row.Kind == "radarr" && interrupt.CompareAndSwap(true, false) {
				result, err := cols.ResolveArrCatalogueBatch(ctx, row, items[:1])
				if err != nil {
					return result, err
				}
				deadline.cancel()
				return result, ctx.Err()
			}
			return cols.ResolveArrCatalogueBatch(ctx, row, items)
		},
	})
	t.Cleanup(a.Close)
	c := &librariesConsole{app: a}
	integrations, libAPI := c.arrIntegrationsHandler(), c.handler()
	var calls atomic.Int32
	var phase atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		wantQuery := ""
		if r.URL.Path == "/sonarr/api/v3/episode" || r.URL.Path == "/sonarr/api/v3/episodefile" {
			wantQuery = "seriesId=21"
		}
		if !strings.HasPrefix(r.UserAgent(), "Ether/") || r.URL.RawQuery != wantQuery {
			t.Errorf("unexpected identity or query: %s %s", r.UserAgent(), r.URL.RawQuery)
		}
		if r.Header.Get("X-Api-Key") != "test-arr-secret" || phase.Load() == 2 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/radarr/api/v3/movie":
			if phase.Load() == 0 {
				_, _ = fmt.Fprint(w, `[{"id":1,"tmdbId":101}]`)
			} else {
				_, _ = fmt.Fprint(w, `[{"id":2,"tmdbId":102},{"id":3,"tmdbId":103}]`)
			}
		case "/sonarr/api/v3/series":
			_, _ = fmt.Fprint(w, `[{"id":21,"tvdbId":810,"statistics":{"episodeFileCount":1}},{"imdbId":" tt0000202 "},{"tmdbId":203}]`)
		case "/sonarr/api/v3/episode":
			_, _ = fmt.Fprint(w, `[{"tvdbId":811,"seasonNumber":1,"episodeNumber":2,"episodeFileId":17},{"tvdbId":812,"seasonNumber":1,"episodeNumber":3,"episodeFileId":0}]`)
		case "/sonarr/api/v3/episodefile", "/radarr/api/v3/rootfolder", "/sonarr/api/v3/rootfolder":
			// File paths and root folders feed local folder discovery.
			_, _ = fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected Arr path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	call := func(h http.Handler, method, path string, body any, status int) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(string(raw))))
		if w.Code != status || strings.Contains(w.Body.String(), "test-arr-secret") {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w
	}
	makeLibrary := func(kind, media string) core.Library {
		t.Helper()
		row := config.ArrIntegration{Kind: kind, Name: "Home", URL: srv.URL + "/" + kind, APIKey: "test-arr-secret"}
		w := call(integrations, "POST", "/", row, 200)
		var saved arrIntegrationDTO
		if err := json.Unmarshal(w.Body.Bytes(), &saved); err != nil || saved.APIKey != "••••" || saved.ID == "" {
			t.Fatalf("connection response: %s (%v)", w.Body, err)
		}
		w = call(libAPI, "POST", "/", map[string]any{
			"name": kind, "mediaType": media, "sources": []string{core.ArrCatalogueSourcePrefix + saved.ID},
		}, 201)
		var lib core.Library
		if err := json.Unmarshal(w.Body.Bytes(), &lib); err != nil {
			t.Fatal(err)
		}
		return lib
	}
	radarr := makeLibrary("radarr", "movie")
	if _, err := a.CreateManualTitle(ctx, catalog.ManualTitleInput{Type: "movie", LibraryID: radarr.ID}, nil); err != core.ErrUnsupported {
		t.Fatalf("manual title in an Arr library: %v", err)
	}
	sonarr := makeLibrary("sonarr", "show")
	if got := calls.Load(); got != 0 {
		t.Fatalf("creation made %d Arr requests", got)
	}
	if err := cat.BrowseSourceLibrary(ctx, radarr.Sources); err != nil || calls.Load() != 0 {
		t.Fatalf("browse did remote work: %v, %d calls", err, calls.Load())
	}
	checkMembers := func(lib core.Library, keys ...core.RatingKey) {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT key FROM libraries_catalogue_members WHERE source_id=? ORDER BY key`, lib.Sources[0])
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for _, key := range keys {
			var got int64
			if !rows.Next() || rows.Scan(&got) != nil || core.RatingKey(got) != key {
				t.Fatalf("member = %d, want %d", got, key)
			}
		}
		if rows.Next() || rows.Err() != nil {
			t.Fatalf("unexpected membership: %v", rows.Err())
		}
	}
	a.refreshDueCatalogueSources(ctx)
	checkMembers(radarr, core.MovieKey(101))
	checkMembers(sonarr, core.ShowKey(201), core.ShowKey(202), core.ShowKey(203))
	var episodeData string
	if err := db.QueryRowContext(ctx, `SELECT data FROM arr_titles WHERE source_id=? AND arr_id=21`, sonarr.Sources[0]).Scan(&episodeData); err != nil {
		t.Fatal(err)
	}
	var show collections.ArrItem
	if err := json.Unmarshal([]byte(episodeData), &show); err != nil {
		t.Fatal(err)
	}
	wantEpisode := collections.ArrEpisodePath{TVDB: 811, Season: 1, Episode: 2}
	if len(show.EpisodePaths) != 1 || show.EpisodePaths[0] != wantEpisode {
		t.Fatalf("Sonarr episode membership without a path mapping: got %+v, want %+v", show.EpisodePaths, wantEpisode)
	}
	a.refreshDueCatalogueSources(ctx)
	// Two catalogue reads, two Sonarr episode/file pairs (the first pair
	// disagrees about file 17), and two root-folder reads.
	const initialCalls = 8
	if got := calls.Load(); got != initialCalls {
		t.Fatalf("fresh sources triggered another Arr request: %d total requests", got)
	}
	phase.Store(1)
	path := "/" + strconv.FormatInt(int64(radarr.ID), 10) + "/sync"
	call(libAPI, "POST", path, nil, 202)
	if calls.Load() != initialCalls {
		t.Fatal("manual sync waited for remote I/O")
	}
	select {
	case <-a.catalogueWake: // The manual request is now being picked up.
	default:
		t.Fatal("manual sync did not wake the scheduler")
	}
	interrupt.Store(true)
	a.refreshDueCatalogueSources(ctx)
	checkMembers(radarr, core.MovieKey(101), core.MovieKey(102))
	var mappingCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM arr_titles WHERE source_id=? AND arr_id IN (1,2)`, radarr.Sources[0]).Scan(&mappingCount); err != nil || mappingCount != 2 {
		t.Fatalf("partial Arr mappings: count %d, error %v", mappingCount, err)
	}
	w := call(libAPI, "GET", "/catalogue-sources", nil, 200)
	if !strings.Contains(w.Body.String(), `"itemCount":1,"listed":2,"health":"loading"`) {
		t.Fatalf("partial status: %s", w.Body)
	}
	select {
	case <-a.catalogueWake:
	default:
		t.Fatal("deadline did not schedule a continuation")
	}
	a.refreshDueCatalogueSources(ctx)
	checkMembers(radarr, core.MovieKey(102), core.MovieKey(103))
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM arr_titles WHERE source_id=? AND arr_id=1`, radarr.Sources[0]).Scan(&mappingCount); err != nil || mappingCount != 0 {
		t.Fatalf("stale Arr mapping after completion: count %d, error %v", mappingCount, err)
	}
	w = call(libAPI, "GET", "/catalogue-sources", nil, 200)
	if !strings.Contains(w.Body.String(), `"itemCount":2,"listed":2,"health":"ok"`) {
		t.Fatalf("finished status: %s", w.Body)
	}
	phase.Store(2)
	call(libAPI, "POST", path, nil, 202)
	a.refreshDueCatalogueSources(ctx)
	checkMembers(radarr, core.MovieKey(102), core.MovieKey(103))
	w = call(libAPI, "GET", "/catalogue-sources", nil, 200)
	if !strings.Contains(w.Body.String(), "Radarr didn't accept that API key") || calls.Load() != initialCalls+3 { // the completed sync above re-read Radarr's root folders
		t.Fatalf("failed sync did not preserve membership/status: %d calls, %s", calls.Load(), w.Body)
	}
}

// cancelledArrDeadline lets the fixture expire a deadline after one match.
type cancelledArrDeadline struct {
	context.Context
	cancel context.CancelFunc
}

func (c cancelledArrDeadline) Err() error {
	if c.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}

func TestArrKindToggle(t *testing.T) {
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg, db: store.OpenTest(t)}
	if err := cfg.Update(func(c *config.Config) error {
		c.ArrIntegrations = []config.ArrIntegration{
			{ID: "movies", Kind: "radarr", Name: "Movies", URL: "http://radarr:7878", APIKey: "movie-token"},
			{ID: "archive", Kind: "radarr", Name: "Archive", URL: "http://archive:7878", APIKey: "archive-token"},
			{ID: "shows", Kind: "sonarr", Name: "Shows", URL: "http://sonarr:8989", APIKey: "show-token"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	handler := (&librariesConsole{app: a}).arrIntegrationsHandler()
	toggle := func(body string, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/kind/radarr", strings.NewReader(body)))
		if w.Code != status || strings.Contains(w.Body.String(), "-token") {
			t.Fatalf("toggle: %d %s", w.Code, w.Body)
		}
	}
	toggle(`{}`, http.StatusBadRequest)
	toggle(`{"enabled":false}`, http.StatusOK)
	rows := cfg.Read().ArrIntegrations
	if len(rows) != 3 || !rows[0].Disabled || !rows[1].Disabled || rows[2].Disabled || rows[0].APIKey != "movie-token" {
		t.Fatalf("disable changed unrelated settings or lost a connection")
	}
	if _, ok := a.arrConnection("arr:movies"); ok {
		t.Fatal("paused connection is available for sync")
	}
	toggle(`{"enabled":true}`, http.StatusOK)
	if row, ok := a.arrConnection("arr:archive"); !ok || row.APIKey != "archive-token" {
		t.Fatal("resume failed to restore the saved connection")
	}
}

func TestArrKindToggleKeepsEnvironmentInstancesLocked(t *testing.T) {
	t.Setenv(config.ArrIntegrationsEnv, `[{"id":"env","kind":"radarr","name":"Env","url":"http://radarr:7878","apiKey":"env-key"}]`)
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.ArrIntegrations = append(c.ArrIntegrations, config.ArrIntegration{
			ID: "owner", Kind: "radarr", Name: "Owner", URL: "http://owner:7878", APIKey: "owner-key",
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg}
	w := httptest.NewRecorder()
	(&librariesConsole{app: a}).arrIntegrationsHandler().ServeHTTP(
		w, httptest.NewRequest(http.MethodPut, "/kind/radarr", strings.NewReader(`{"enabled":false}`)),
	)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("locked toggle: %d %s", w.Code, w.Body)
	}
	if _, ok := a.arrConnection("arr:owner"); !ok {
		t.Fatal("rejected toggle partially disabled the owner's connection")
	}
	if _, ok := a.arrConnection("arr:env"); !ok {
		t.Fatal("environment connection became unavailable")
	}
}
