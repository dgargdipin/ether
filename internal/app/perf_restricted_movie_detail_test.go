package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
)

// The fixture's Featured Clips labels are on plugin items. Infuse discovers
// movieId from the built-in Movies view, so give the existing share one
// native movie from the credited prefix common to both scales. Choose an
// older digital release so detail does not depend on new-release evidence.
func stockRestrictedMovieDetail(ctx context.Context, a *App, now time.Time) (core.RatingKey, error) {
	settledBefore := now.AddDate(-1, 0, 0).Unix()
	var key core.RatingKey
	err := a.db.QueryRowContext(ctx, `SELECT t.key FROM catalog_titles t
		JOIN catalog_home_release h ON h.key=t.key
		WHERE t.key BETWEEN ? AND ? AND t.type='movie' AND t.manual_type=''
		AND t.adult=0 AND t.browsable=1 AND t.detail=1
		AND t.content_rating IN ('G','PG') AND t.rating>0
		AND t.released_ts>0 AND t.released_ts<=? AND h.checked=1 AND h.earliest_ts>0 AND h.earliest_ts<=?
		AND NOT EXISTS (SELECT 1 FROM catalog_genres g WHERE g.key=t.key AND g.genre='Science Fiction')
		AND NOT EXISTS (SELECT 1 FROM catalog_studios s WHERE s.key=t.key AND s.studio='Fixture restricted cut')
		AND EXISTS (SELECT 1 FROM catalog_studios s WHERE s.key=t.key AND s.studio<>'')
		AND EXISTS (SELECT 1 FROM catalog_credits c WHERE c.key=t.key AND c.kind='cast' AND c.person_tmdb>0 AND c.name<>'')
		ORDER BY t.key LIMIT 1`, core.MovieKey(1), core.MovieKey(64), settledBefore, settledBefore).Scan(&key)
	if err != nil {
		return 0, fmt.Errorf("selecting the restricted movie detail fixture: %w", err)
	}
	result, err := a.catalog.BulkTags(ctx, []core.RatingKey{key}, []string{routeSweepMovieShareLabel}, nil)
	if err != nil {
		return 0, fmt.Errorf("tagging the restricted movie detail fixture: %w", err)
	}
	if len(result.Skipped) != 0 {
		return 0, fmt.Errorf("could not tag the restricted movie detail fixture %s", key)
	}
	return key, nil
}

func TestRestrictedMovieDetailFixture(t *testing.T) {
	ctx, dir, now := t.Context(), t.TempDir(), perfGateNow()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	err = cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Frontends = map[string]config.Frontend{"jellyfin": {Enabled: true}}
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		c.Availability.MovieMode = config.ModeDigital
		return nil
	})
	cfg.Close()
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	scale := perfharness.Scale{Movies: 196, Shows: 2, SeasonsPerShow: 1, EpisodesPerSeason: 1, Viewers: perfharness.RestrictedViewer, PluginItems: 125}
	if err := perfharness.Generate(ctx, db, scale.WithSharedCatalogue(scale), now); err != nil {
		t.Fatal(err)
	}
	viewers, err := perfharness.MintCredentials(ctx, db, perfharness.RestrictedViewer+1)
	if err != nil {
		t.Fatal(err)
	}
	if len(viewers) <= perfharness.RestrictedViewer {
		t.Fatal("fixture did not create the restricted viewer")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	viewer := viewers[perfharness.RestrictedViewer]
	a, err := New(ctx, Options{DataDir: dir, CatalogNow: perfGateNow, fixtureNow: perfGateNow})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	if err := a.safety.Put(ctx, viewer.ID, safety.Policy{BlockedGenres: []string{"Science Fiction"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.catalog.PutViewerRules(ctx, viewer.ID, catalog.ViewerRules{
		Mode: "custom", VisibilityDefault: "show", Exclusions: []core.LibraryExclusion{{
			Action: "hide", MediaType: "movie", Match: "all",
			Rules: []core.CollectionRule{{Field: "studio", Op: "in", Value: json.RawMessage(`["Fixture restricted cut"]`)}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	inst, mounted := a.frontends.registry.Instance("jellyfin")
	if !mounted {
		inst, err = a.frontends.registry.Mount(ctx, core.Protocol("jellyfin"))
		if err != nil {
			t.Fatal(err)
		}
	}
	handler := inst.Handler()
	clients := restrictedListings(gateSequence(perfharness.Only(perfharness.Clients(), []string{"infuse-jellyfin"}), false))
	if len(clients) != 1 {
		t.Fatal("restricted Infuse client is missing")
	}
	client := clients[0]
	step := func(name string) perfharness.Step {
		t.Helper()
		index := slices.IndexFunc(client.Steps, func(s perfharness.Step) bool { return s.Name == name })
		if index < 0 {
			t.Fatalf("restricted Infuse step %q is missing", name)
		}
		return client.Steps[index]
	}
	vars := map[string]string{"username": viewer.Username, "password": perfharness.Password}
	request := func(s perfharness.Step, status int) []byte {
		t.Helper()
		replace := strings.NewReplacer("{username}", vars["username"], "{password}", vars["password"],
			"{userId}", vars["userId"], "{moviesView}", vars["moviesView"], "{movieId}", vars["movieId"])
		method := s.Method
		if method == "" {
			method = http.MethodGet
		}
		req := httptest.NewRequestWithContext(ctx, method, replace.Replace(s.Path), strings.NewReader(replace.Replace(s.Body)))
		auth := `MediaBrowser Client="Infuse-Library", Device="Apple TV", DeviceId="restricted-movie-detail", Version="8.1"`
		if vars["token"] != "" {
			auth += `, Token="` + vars["token"] + `"`
		}
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "Infuse-Library/8.1")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s returned %d, want %d: %s", s.Name, w.Code, status, w.Body.String())
		}
		return w.Body.Bytes()
	}
	client.SignIn.Discover(vars, request(*client.SignIn, http.StatusOK))
	views := step("/UserViews")
	views.Discover(vars, request(views, http.StatusOK))
	if vars["moviesView"] == "" {
		t.Fatal("restricted Infuse session did not discover the Movies view")
	}
	page, detail := step("movies p1 SortName"), step("movie detail People")
	page.Discover(vars, request(page, http.StatusOK))
	if vars["movieId"] != "" {
		t.Fatal("unlabelled fixture unexpectedly supplied a native movie")
	}

	selected, err := stockRestrictedMovieDetail(ctx, a, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DrainOnlineWork(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	page.Discover(vars, request(page, http.StatusOK))
	if want := ids.RatingKeyGUID(selected); vars["movieId"] != want {
		t.Fatalf("restricted Movies page discovered %q, want %s", vars["movieId"], want)
	}
	var item struct {
		ID, OfficialRating string
		CommunityRating    float64
		People, Studios    []struct{ Name string }
	}
	if err := json.Unmarshal(request(detail, http.StatusOK), &item); err != nil {
		t.Fatal(err)
	}
	want, err := a.catalog.CachedTitle(ctx, selected)
	if err != nil {
		t.Fatal(err)
	}
	castFound := false
	for _, person := range item.People {
		if slices.ContainsFunc(want.Cast, func(credit core.Person) bool { return credit.Name == person.Name }) {
			castFound = true
			break
		}
	}
	if item.ID != vars["movieId"] || item.OfficialRating != want.ContentRating || item.CommunityRating <= 0 || !castFound ||
		len(item.Studios) == 0 || !slices.Contains(want.Studios, item.Studios[0].Name) {
		t.Fatalf("restricted movie detail omitted expected metadata: %+v", item)
	}
	removed, err := a.catalog.BulkTags(ctx, []core.RatingKey{selected}, nil, []string{routeSweepMovieShareLabel})
	if err != nil || removed.Changed != 1 {
		t.Fatalf("removing the fixture's share label changed %d titles: %v", removed.Changed, err)
	}
	if err := store.DrainOnlineWork(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	request(detail, http.StatusNotFound)
}
