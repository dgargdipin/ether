package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

const routeSweepMovieShareLabel = "Featured Clips"

// The restricted fixture shares this label and the built-in libraries.
// The generated clips carrying the label are outside those libraries. Tag
// one released, rating-eligible movie shared by the common sweep window
// and the collection behind SweepVelaTitleRow. The restricted viewer must
// discover a real row handle from its own Home response.
func stockRouteSweepRestrictedMovie(ctx context.Context, a *App, now time.Time) (core.RatingKey, error) {
	var key core.RatingKey
	err := a.db.QueryRowContext(ctx, `SELECT t.key FROM collections_specs s
		JOIN collections_members m ON m.spec_id=s.id
		JOIN catalog_titles t ON t.key=m.key
		WHERE s.build_hash='matrix-build-1' AND t.key BETWEEN ? AND ?
		AND t.type='movie' AND t.adult=0 AND t.browsable=1
		AND t.content_rating IN ('G','PG') AND t.released_ts>0 AND t.released_ts<=?
		ORDER BY t.key LIMIT 1`, core.MovieKey(perfharness.SweepAnchorMovie), core.MovieKey(perfharness.SweepAnchorMovie+95), now.Unix()).Scan(&key)
	if err != nil {
		return 0, fmt.Errorf("selecting the restricted route sweep movie: %w", err)
	}
	result, err := a.catalog.BulkTags(ctx, []core.RatingKey{key}, []string{routeSweepMovieShareLabel}, nil)
	if err != nil {
		return 0, fmt.Errorf("tagging the restricted route sweep movie: %w", err)
	}
	if len(result.Skipped) != 0 {
		return 0, fmt.Errorf("could not tag the restricted route sweep movie %s", key)
	}
	return key, nil
}

func TestRouteSweepStremioRestrictedFixtureAccess(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	database := store.Options{DataDir: dir}
	if os.Getenv(store.TestPostgresEnv) != "" {
		database.URL = clusterSchemaURL(t)
	}
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	err = cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Frontends = map[string]config.Frontend{"stremio": {Enabled: true}}
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		c.Server.BindAddress = "127.0.0.1"
		if database.URL != "" {
			c.Database = config.Database{Driver: config.DatabasePostgres, URL: database.URL, Mode: config.DatabaseModeCluster}
		}
		return nil
	})
	cfg.Close()
	if err != nil {
		t.Fatal(err)
	}
	// Load the fixture share through the auth service's normal startup path.
	db, dialect, err := store.OpenWith(ctx, database)
	if err != nil {
		t.Fatal(err)
	}
	var viewer int64
	err = db.QueryRowContext(ctx, `INSERT INTO auth_users(username,title,origin,active,restricted,allowed_libraries,max_content_rating,created_at,updated_at)
		VALUES('viewer02','Restricted viewer','local',1,1,'[1,2]','PG',?,?) RETURNING id`, perfGateNow().Unix(), perfGateNow().Unix()).Scan(&viewer)
	if err == nil {
		_, err = db.ExecContext(ctx, `INSERT INTO auth_plex_defaults(user_id,plex_id,payload,updated_at) VALUES(?,9002,?,?)`, viewer,
			`{"filterMovies":"contentRating!=NC-17|label=Featured%20Clips","filterTelevision":"contentRating!=TV-MA%2CNC-17|label!=Hidden","hasSettings":true}`, perfGateNow().Unix())
	}
	closeErr := db.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("storing the restricted fixture viewer: %v, close: %v", err, closeErr)
	}
	a, err := New(ctx, Options{DataDir: dir, CatalogNow: perfGateNow, fixtureNow: perfGateNow})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	if got := store.DialectOf(a.db); got != dialect {
		t.Fatalf("restricted Stremio fixture backend = %s, want %s", got, dialect)
	}
	t.Logf("restricted Stremio fixture backend: %s", dialect)
	a.frontends.start(ctx, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 32450})
	const firstMovie = perfharness.SweepAnchorMovie
	for n, rating := range []string{"PG", "PG", "R"} {
		id := int64(firstMovie + n)
		if err := a.catalog.UpsertDetailedTitle(ctx, core.Title{
			Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: fmt.Sprintf("Sweep movie %d", id),
			ContentRating: rating, Released: perfGateNow().AddDate(-2, 0, 0),
		}); err != nil {
			t.Fatal(err)
		}
	}
	// The first eligible movie is outside the pinned collection. Only
	// the second can supply both the Stremio catalog and Vela Home.
	var collectionID int64
	if err := a.db.QueryRowContext(ctx, `INSERT INTO collections_specs(spec_json,build_hash,item_count)
		VALUES('{}','matrix-build-1',2) RETURNING id`).Scan(&collectionID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO collections_members(spec_id,pos,key) VALUES(?,0,?),(?,1,?)`,
		collectionID, core.MovieKey(firstMovie+1), collectionID, core.MovieKey(firstMovie+2)); err != nil {
		t.Fatal(err)
	}
	if _, err := stockRouteSweepRestrictedMovie(ctx, a, perfGateNow()); err != nil {
		t.Fatal(err)
	}
	if err := a.catalog.SetTitleTags(ctx, core.MovieKey(firstMovie+2), []string{routeSweepMovieShareLabel}); err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	credential, err := grants.Issue(ctx, viewer, nil, "stremio", core.Device{ID: "sweep-stremio-viewer"})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:32450/stremio/"+url.PathEscape(credential)+path, nil)
		r.RemoteAddr = "127.0.0.1:55000"
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		return w
	}
	var catalog struct{ Metas []struct{ ID string } }
	w := get("/catalog/movie/ether-movies.json")
	wantID := fmt.Sprintf("tmdb:%d", firstMovie+1)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &catalog) != nil || len(catalog.Metas) != 1 || catalog.Metas[0].ID != wantID {
		t.Fatalf("restricted catalog status %d, items %v, want only %s", w.Code, catalog.Metas, wantID)
	}
	for _, resource := range []string{"meta", "stream"} {
		for n, want := range []int{http.StatusNotFound, http.StatusOK, http.StatusNotFound} {
			id := fmt.Sprintf("tmdb:%d", firstMovie+n)
			if got := get("/" + resource + "/movie/" + id + ".json").Code; got != want {
				t.Errorf("%s %s returned %d, want %d", resource, id, got, want)
			}
		}
	}
}
