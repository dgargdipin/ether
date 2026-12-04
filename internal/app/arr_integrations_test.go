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
	a.wireCatalogueSources()
	t.Cleanup(a.Close)
	c := &librariesConsole{app: a}
	integrations, libAPI := c.arrIntegrationsHandler(), c.handler()
	var calls atomic.Int32
	var phase atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !strings.HasPrefix(r.UserAgent(), "Ether/") || r.URL.RawQuery != "" {
			t.Errorf("unexpected identity or query: %s %s", r.UserAgent(), r.URL.RawQuery)
		}
		if r.Header.Get("X-Api-Key") != "test-arr-secret" || phase.Load() == 2 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/radarr/api/v3/movie":
			if phase.Load() == 0 {
				_, _ = fmt.Fprint(w, `[{"tmdbId":101}]`)
			} else {
				_, _ = fmt.Fprint(w, `[{"tmdbId":102}]`)
			}
		case "/sonarr/api/v3/series":
			_, _ = fmt.Fprint(w, `[{"tvdbId":810},{"imdbId":" tt0000202 "},{"tmdbId":203}]`)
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
	a.refreshDueCatalogueSources(ctx)
	if got := calls.Load(); got != 2 {
		t.Fatalf("fresh sources should use one request each, got %d", got)
	}
	phase.Store(1)
	path := "/" + strconv.FormatInt(int64(radarr.ID), 10) + "/sync"
	call(libAPI, "POST", path, nil, 202)
	if calls.Load() != 2 {
		t.Fatal("manual sync waited for remote I/O")
	}
	a.refreshDueCatalogueSources(ctx)
	checkMembers(radarr, core.MovieKey(102))
	phase.Store(2)
	call(libAPI, "POST", path, nil, 202)
	a.refreshDueCatalogueSources(ctx)
	checkMembers(radarr, core.MovieKey(102))
	w := call(libAPI, "GET", "/catalogue-sources", nil, 200)
	if !strings.Contains(w.Body.String(), "Radarr didn't accept that API key") || calls.Load() != 4 {
		t.Fatalf("failed sync did not preserve membership/status: %d calls, %s", calls.Load(), w.Body)
	}
}
