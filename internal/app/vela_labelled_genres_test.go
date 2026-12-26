package app

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestVelaLibrariesGenreCacheRespectsCurrentViewerAccess(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppConfigured(t, true, Options{
		CatalogNow: perfGateNow, fixtureNow: perfGateNow,
		fixtureDisablePluginScheduler: true, fixtureEphemeralFrontendPorts: true,
	}, func(c *config.Config) {
		c.Frontends = map[string]config.Frontend{"vela": {Enabled: true}}
	})
	if store.DialectOf(a.db) != store.SQLite {
		t.Skip("SQLite genre count cache")
	}
	const shareLabel = "Shared"
	share := plextv.ShareDefaults{FilterMovies: "label=" + shareLabel, FilterTelevision: "label!=Hidden", HasSettings: true}
	if err := a.users.SyncFriends(ctx, []plextv.Friend{
		{PlexID: 811, Username: "genre-alice", Token: "genre-alice-plex", AllLibs: true, Share: share},
		{PlexID: 812, Username: "genre-bob", Token: "genre-bob-plex", AllLibs: true, Share: share},
	}); err != nil {
		t.Fatal(err)
	}
	alice, bob := a.users.ActivePlexUserByPlexID(811), a.users.ActivePlexUserByPlexID(812)
	if alice == nil || bob == nil || alice.ID == bob.ID || alice.IsOwner || bob.IsOwner {
		t.Fatal("expected two distinct non-owner viewers")
	}
	update := func(viewer *core.User, rating string, libs ...core.LibraryID) {
		t.Helper()
		viewer.MaxContentRating, viewer.AllowedLibraries = rating, libs
		if err := a.users.UpdateUser(ctx, *viewer); err != nil {
			t.Fatal(err)
		}
	}
	update(alice, "PG", core.LibraryMovies)
	update(bob, "PG-13", core.LibraryMovies, core.LibraryShows)

	released := perfGateNow().AddDate(-3, 0, 0)
	drama, comedy, history, mystery := core.MovieKey(8001), core.MovieKey(8002), core.MovieKey(8003), core.MovieKey(8004)
	for _, title := range []core.Title{
		{Key: drama, Type: core.TypeMovie, Title: "Shared drama", ContentRating: "G", Genres: []string{"Drama"}, Released: released},
		{Key: comedy, Type: core.TypeMovie, Title: "Shared comedy", ContentRating: "G", Genres: []string{"Comedy"}, Released: released},
		{Key: history, Type: core.TypeMovie, Title: "Shared history", ContentRating: "PG", Genres: []string{"History"}, Released: released},
		{Key: mystery, Type: core.TypeMovie, Title: "Shared mystery", ContentRating: "PG-13", Genres: []string{"Mystery"}, Released: released},
		{Key: core.ShowKey(8001), Type: core.TypeShow, Title: "Public documentary", ContentRating: "TV-G", Genres: []string{"Documentary"}, Released: released, LastAirDate: released, LeafCount: 1},
	} {
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	tags, err := a.catalog.BulkTags(ctx, []core.RatingKey{drama, comedy, history, mystery}, []string{shareLabel}, nil)
	if err != nil || len(tags.Skipped) != 0 {
		t.Fatalf("stock share label: %+v, %v", tags, err)
	}

	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	vela, err := a.frontends.registry.Mount(ctx, "vela")
	if err != nil {
		t.Fatal(err)
	}
	handler := vela.Handler()
	signIn := func(viewer *core.User) string {
		t.Helper()
		const password = "fixture-password-123"
		if err := local.UpsertPassword(ctx, viewer.ID, viewer.Username, password); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"idempotencyKey":%q,"username":%q,"password":%q,"device":{"id":%q,"platform":"web"}}`,
			viewer.Username, viewer.Username, password, viewer.Username)
		req := httptest.NewRequest(http.MethodPost, "/vela/v0/auth/sign-in", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Vela-Device-Id", viewer.Username)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var login struct{ AccessToken string }
		if err := json.Unmarshal(w.Body.Bytes(), &login); err != nil || w.Code != http.StatusOK || login.AccessToken == "" {
			t.Fatalf("sign in %s: HTTP %d, decode %v", viewer.Username, w.Code, err)
		}
		return login.AccessToken
	}
	aliceToken, bobToken := signIn(alice), signIn(bob)
	if !a.quiesce(ctx, 10*time.Second) {
		t.Fatal("fixture did not settle before requests")
	}

	read := func(viewer *core.User, token string, aggregates int64, expected map[string][]string) {
		t.Helper()
		measured, stats := store.WithQueryStats(ctx)
		stats.TrackAllStatements()
		req := httptest.NewRequestWithContext(measured, http.MethodGet, "/vela/v0/libraries", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Vela-Device-Id", viewer.Username)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var page struct {
			Items []struct {
				Kind   string
				Browse struct {
					Filters struct{ Genres []string }
				}
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK {
			t.Fatalf("libraries for %s: HTTP %d, decode %v: %s", viewer.Username, w.Code, err, w.Body.String())
		}
		actual := map[string][]string{}
		for _, item := range page.Items {
			actual[item.Kind] = item.Browse.Filters.Genres
		}
		if len(page.Items) != len(expected) || !maps.EqualFunc(actual, expected, slices.Equal[[]string]) {
			t.Fatalf("libraries for %s: got %v, want %v", viewer.Username, actual, expected)
		}
		var counted int64
		for _, statement := range stats.Statements() {
			if strings.Contains(statement.SQL, "SELECT g.genre, COUNT(*)") {
				counted += statement.Count
			}
		}
		if counted != aggregates {
			t.Fatalf("genre aggregates for %s: got %d, want %d", viewer.Username, counted, aggregates)
		}
	}

	aliceLibraries := map[string][]string{"movies": {"Comedy", "Drama", "History"}}
	bobLibraries := map[string][]string{"movies": {"Comedy", "Drama", "History", "Mystery"}, "shows": {"Documentary"}}
	read(alice, aliceToken, 1, aliceLibraries)
	read(bob, bobToken, 2, bobLibraries)
	read(alice, aliceToken, 0, aliceLibraries)
	read(bob, bobToken, 0, bobLibraries)

	update(bob, "G", core.LibraryMovies, core.LibraryShows)
	bobLibraries["movies"] = []string{"Comedy", "Drama"}
	read(bob, bobToken, 2, bobLibraries)
	read(bob, bobToken, 0, bobLibraries)

	// A durable label edit must invalidate warm results even without an
	// in-process catalogue write or a new client credential.
	if _, err := a.db.ExecContext(ctx, `DELETE FROM catalog_owner_tags WHERE key=? AND tag='shared'`, drama); err != nil {
		t.Fatal(err)
	}
	bobLibraries["movies"] = []string{"Comedy"}
	read(bob, bobToken, 2, bobLibraries)
	read(bob, bobToken, 0, bobLibraries)
	aliceLibraries["movies"] = []string{"Comedy", "History"}
	read(alice, aliceToken, 1, aliceLibraries)
	read(alice, aliceToken, 0, aliceLibraries)

	update(bob, "G", core.LibraryShows)
	delete(bobLibraries, "movies")
	read(bob, bobToken, 1, bobLibraries)
	read(bob, bobToken, 0, bobLibraries)
	read(alice, aliceToken, 1, aliceLibraries)
	read(alice, aliceToken, 0, aliceLibraries)
}
