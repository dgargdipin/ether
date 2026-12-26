package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

// What somebody waits for is never background work. Here every background
// writer (SQLite) or every background connection (PostgreSQL) is taken for the
// whole test, and everything a person opens for the first time still has to
// become complete. A new page belongs in this list.
func TestPeopleNeverWaitForBackgroundWork(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			if driver == "postgres" && os.Getenv(store.TestPostgresEnv) == "" {
				t.Skip("set " + store.TestPostgresEnv)
			}
			testPeopleFirst(t, driver == "postgres")
		})
	}
}

const peopleFirstLimit = time.Minute

// peopleFirstTMDB knows any series, with one season of two episodes, and any
// film.
func peopleFirstTMDB(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	const aired = "2021-10-29"
	var id, season int64
	var body any
	path := r.URL.Path
	switch {
	case scanPath(path, "/3/tv/%d/season/%d", &id, &season):
		var episodes []any
		for e := int64(1); e <= 2; e++ {
			episodes = append(episodes, map[string]any{"id": id*10 + e, "name": fmt.Sprint("Part ", e), "season_number": season, "episode_number": e, "air_date": aired, "show_id": id})
		}
		body = map[string]any{"id": id, "name": "Season 1", "season_number": season, "air_date": aired, "episodes": episodes}
	case scanPath(path, "/3/tv/%d", &id):
		body = map[string]any{"id": id, "name": fmt.Sprint("Series ", id), "original_language": "en", "first_air_date": aired, "last_air_date": aired, "status": "Ended", "number_of_seasons": 1, "number_of_episodes": 2, "vote_count": 500, "popularity": 30,
			"seasons": []any{map[string]any{"id": id, "name": "Season 1", "season_number": 1, "episode_count": 2, "air_date": aired}}}
	case scanPath(path, "/3/movie/%d", &id):
		body = map[string]any{"id": id, "title": fmt.Sprint("Film ", id), "original_language": "en", "release_date": aired, "status": "Released", "runtime": 100, "tagline": "Loaded", "vote_count": 500, "popularity": 30}
	default:
		http.Error(w, `{"status_code":34}`, http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(body)
}

func scanPath(path, format string, args ...any) bool {
	n, err := fmt.Sscanf(path, format, args...)
	return err == nil && n == len(args)
}

func testPeopleFirst(t *testing.T, postgres bool) {
	ctx := t.Context()
	provider := httptest.NewServer(http.HandlerFunc(peopleFirstTMDB))
	defer provider.Close()
	t.Setenv("ETHER_TMDB_BASE_URL", provider.URL+"/3")

	dir := t.TempDir()
	database := config.Database{}
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := perfharness.Generate(ctx, db, perfharness.Scale{Movies: 300, Shows: 30, SeasonsPerShow: 1, EpisodesPerSeason: 2, Viewers: 2, HistoryPerViewer: 30, InProgressPerViewer: 5}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if postgres {
		database = config.Database{Driver: config.DatabasePostgres, URL: clusterSchemaURL(t), Mode: config.DatabaseModeStandalone}
		target, _, err := store.OpenWith(ctx, store.Options{Driver: "postgres", URL: database.URL})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CopyLogical(ctx, db, target, nil); err != nil {
			t.Fatal(err)
		}
		db.Close()
		db, dir = target, t.TempDir()
	}
	creds, err := perfharness.MintCredentials(ctx, db, 1)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	a := setupTestAppIn(t, dir, true, Options{}, func(c *config.Config) {
		if postgres {
			c.Database = database
		}
		c.Catalog.TMDBKey = "test-key"
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "vela": {Enabled: true}, "jellyfin": {Enabled: true}}
		c.Server.BindAddress = "127.0.0.1"
	})
	server := httptest.NewServer(a.Handler())
	defer server.Close()
	a.frontends.start(ctx, server.Listener.Addr())
	jellyfin, ok := a.frontends.registry.Instance("jellyfin")
	if !ok {
		t.Fatal("jellyfin is not mounted")
	}
	request := func(ctx context.Context, h http.Handler, method, path, body string, head map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		r.Header.Set("Accept", "application/json")
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		for k, v := range head {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	var velaAuth struct{ AccessToken string }
	var jellyfinAuth struct{ AccessToken string }
	for _, login := range []struct {
		h          http.Handler
		path, body string
		head       map[string]string
		out        any
	}{
		{a.Handler(), "/vela/v0/auth/sign-in", fmt.Sprintf(`{"idempotencyKey":"k","username":%q,"password":%q,"device":{"id":"device","name":"device","platform":"web"}}`, creds[0].Username, perfharness.Password), nil, &velaAuth},
		{jellyfin.Handler(), "/Users/AuthenticateByName", fmt.Sprintf(`{"Username":%q,"Pw":%q}`, creds[0].Username, perfharness.Password), map[string]string{"Authorization": `MediaBrowser Client="Web", DeviceId="device"`}, &jellyfinAuth},
	} {
		if w := request(ctx, login.h, http.MethodPost, login.path, login.body, login.head); json.Unmarshal(w.Body.Bytes(), login.out) != nil || w.Code != http.StatusOK {
			t.Fatalf("sign in at %s: %d %.300s", login.path, w.Code, w.Body)
		}
	}
	velaHead := map[string]string{"Authorization": "Bearer " + velaAuth.AccessToken, "X-Vela-Device-Id": "device"}
	plexHead := map[string]string{"X-Plex-Token": creds[0].PlexToken, "X-Plex-Client-Identifier": "client", "X-Plex-Product": "Plex for Apple TV", "X-Plex-Platform": "tvOS"}
	jellyfinHead := map[string]string{"X-Emby-Token": jellyfinAuth.AccessToken, "X-Emby-Device-Id": "device"}

	holdBackgroundWork(t, a.db)

	count := func(pattern string) func(*httptest.ResponseRecorder) int {
		re := regexp.MustCompile(pattern)
		return func(w *httptest.ResponseRecorder) int { return len(re.FindAllString(w.Body.String(), -1)) }
	}
	series, film := int64(700000), int64(710000)
	nextSeries := func() core.RatingKey { series++; return core.ShowKey(series) }
	vela := func(key core.RatingKey) string { return fmt.Sprintf("/vela/v0/titles/%016x%016x", 1, int64(key)) }
	velaSeries, velaFilm := nextSeries(), core.MovieKey(film)
	plexSeries, plexSeason := nextSeries(), core.SeasonKey(series, 1)
	jellyfinSeries, jellyfinEpisodes := nextSeries(), nextSeries()
	for _, page := range []struct {
		name         string
		h            http.Handler
		method, path string
		body         string
		head         map[string]string
		complete     func(*httptest.ResponseRecorder) bool
	}{
		{"series in Vela", a.Handler(), "GET", vela(velaSeries), "", velaHead, func(w *httptest.ResponseRecorder) bool {
			var page struct{ Seasons, Episodes []json.RawMessage }
			_ = json.Unmarshal(w.Body.Bytes(), &page)
			return len(page.Seasons) == 1 && len(page.Episodes) == 2
		}},
		{"film in Vela", a.Handler(), "GET", vela(velaFilm), "", velaHead, func(w *httptest.ResponseRecorder) bool { return count(`Film 710000`)(w) > 0 }},
		{"seasons in Plex", a.Handler(), "GET", fmt.Sprintf("/library/metadata/%d/children", plexSeries), "", plexHead, func(w *httptest.ResponseRecorder) bool { return count(`"type":"season"`)(w) == 1 }},
		{"episodes in Plex", a.Handler(), "GET", fmt.Sprintf("/library/metadata/%d/children", plexSeason), "", plexHead, func(w *httptest.ResponseRecorder) bool { return count(`"type":"episode"`)(w) == 2 }},
		{"seasons in Jellyfin", jellyfin.Handler(), "GET", "/Shows/" + ids.RatingKeyGUID(jellyfinSeries) + "/Seasons", "", jellyfinHead, func(w *httptest.ResponseRecorder) bool { return count(`"Type":"Season"`)(w) == 1 }},
		{"episodes in Jellyfin", jellyfin.Handler(), "GET", "/Shows/" + ids.RatingKeyGUID(jellyfinEpisodes) + "/Episodes", "", jellyfinHead, func(w *httptest.ResponseRecorder) bool { return count(`"Type":"Episode"`)(w) == 2 }},
		{"search in Vela", a.Handler(), "POST", "/vela/v0/search", `{"idempotencyKey":"k","query":"series 700001","mode":"auto","limit":20}`, velaHead, func(w *httptest.ResponseRecorder) bool { return count(`"Series 700001"`)(w) > 0 }},
		{"Home in Plex", a.Handler(), "GET", "/hubs/promoted?count=12&includeMeta=1", "", plexHead, func(w *httptest.ResponseRecorder) bool {
			return w.Header().Get("X-Ether-Home-Partial") == "" && count(`"hubIdentifier"`)(w) > 3
		}},
	} {
		// No time decides whether this passes. The limit only ends a page that
		// waits for the background, which never moves here.
		opened := time.Now()
		visit, leave := context.WithTimeout(ctx, peopleFirstLimit)
		for {
			w := request(visit, page.h, page.method, page.path, page.body, page.head)
			if w.Code == http.StatusOK && page.complete(w) {
				t.Logf("%s complete after %s", page.name, time.Since(opened).Round(time.Millisecond))
				break
			}
			if visit.Err() != nil {
				t.Errorf("%s waits for background work: %d %.400s", page.name, w.Code, w.Body)
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		leave()
	}
}

// holdBackgroundWork takes every place background work has in the database
// until the test ends.
func holdBackgroundWork(t *testing.T, db *sql.DB) {
	t.Helper()
	background := store.BackgroundDB(db)
	if background == db {
		t.Cleanup(store.HoldBackgroundWriters(t.Context(), db))
		return
	}
	for range background.Stats().MaxOpenConnections {
		conn, err := background.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
	}
}
