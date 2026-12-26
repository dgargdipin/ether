package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHomeVideoSearchAndContinueAcrossClientRoutes(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	opts := serverStoreOptions(false)
	opts.DataDir, opts.Logger = dir, quietLog()
	beforeUpgrade := store.WithMigrationCeiling(ctx, map[string]int{
		"availability_console_reads": 0, "availability_title_checks_retired": 0,
	})
	db, _, err := store.OpenWith(beforeUpgrade, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	a := setupTestAppIn(t, dir, true, Options{
		fixtureDisableAvailability: true, fixtureEphemeralFrontendPorts: true,
	}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
		cfg.Frontends = map[string]config.Frontend{
			"plex":     {Enabled: true},
			"jellyfin": {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}},
			"emby":     {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}},
			"vela":     {Enabled: true},
		}
	})
	if err := store.FinishUpgradeSnapshot(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	fixture := seedHomeVideoFlow(t, a)
	viewer := *fixture.viewer
	viewer.AllowedLibraries = []core.LibraryID{core.LibraryShows, fixture.library}
	if err := a.users.UpdateUser(ctx, viewer); err != nil {
		t.Fatal(err)
	}
	limited, err := a.users.ActiveUser(ctx, viewer.ID)
	if err != nil || limited == nil || limited.AllowsLibrary(core.LibraryMovies) ||
		!limited.AllowsLibrary(core.LibraryShows) || !limited.AllowsLibrary(fixture.library) {
		t.Fatalf("viewer needs access to Shows and Family videos only: %v, %v", limited, err)
	}
	present := libraries.DefaultCataloguePresentations(core.TypeMovie)
	present.Plex = nil
	if err := a.libraries.SetPresent(ctx, core.LibraryMovies, present); err != nil {
		t.Fatal(err)
	}
	if err := a.state.Progress(ctx, fixture.viewer.ID, fixture.first, homeVideoResume, time.Hour, "paused"); err != nil {
		t.Fatal(err)
	}
	if err := a.state.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	a.frontends.control.Reconcile(a.frontends.ctx, a.cfg.Read())
	a.frontends.publishLibrarySections()

	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := ids.GUID(ids.User, fixture.viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]map[string]string{
		"plex": {
			"X-Plex-Token": homeVideoPlexToken, "X-Plex-Product": "Plex for Mac",
			"X-Plex-Platform": "macOS", "X-Plex-Client-Identifier": "home-video-mac",
		},
	}
	for _, surface := range []string{"vela", "jellyfin", "emby"} {
		device := core.Device{ID: "fixture-home-video-" + surface}
		token, err := grants.Issue(ctx, fixture.viewer.ID, nil, surface, device)
		if err != nil {
			t.Fatal(err)
		}
		if surface == "vela" {
			if _, err := grants.IssueRefresh(ctx, surface, token, device); err != nil {
				t.Fatal(err)
			}
			headers[surface] = map[string]string{"Authorization": "Bearer " + token, "X-Vela-Device-Id": device.ID}
		} else {
			headers[surface] = map[string]string{
				"Authorization": fmt.Sprintf(`MediaBrowser Client="Fixture", Device="TV", DeviceId=%q, Version="10.9.0", Token=%q`, device.ID, token),
			}
		}
	}
	call := func(t *testing.T, surface, method, path, body string) []byte {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		r.Host, r.RemoteAddr = "localhost:32400", "127.0.0.1:40100"
		r.Header.Set("Accept", "application/json")
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		for key, value := range headers[surface] {
			r.Header.Set(key, value)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		if raw := w.Body.Bytes(); w.Code != http.StatusOK || !json.Valid(raw) {
			t.Fatalf("%s %s returned HTTP %d: %.1500s", method, path, w.Code, raw)
		}
		return w.Body.Bytes()
	}
	search := func(t *testing.T, surface, query string) []string {
		t.Helper()
		var raw []byte
		switch surface {
		case "plex":
			raw = call(t, surface, http.MethodGet, "/hubs/search?query="+url.QueryEscape(query), "")
			type item struct{ RatingKey string }
			var results struct {
				MediaContainer struct {
					Metadata []item
					Hub      []struct{ Metadata []item }
				}
			}
			if err := json.Unmarshal(raw, &results); err != nil {
				t.Fatal(err)
			}
			metadata := results.MediaContainer.Metadata
			for _, hub := range results.MediaContainer.Hub {
				metadata = append(metadata, hub.Metadata...)
			}
			keys := make([]string, 0, len(metadata))
			for _, result := range metadata {
				keys = append(keys, result.RatingKey)
			}
			return keys
		case "vela":
			body := fmt.Sprintf(`{"query":%q,"mode":"fast"}`, query)
			raw = call(t, surface, http.MethodPost, "/vela/v0/search", body)
		default:
			path := "/" + surface + "/Users/" + userID + "/Items?Recursive=true&SearchTerm=" + url.QueryEscape(query)
			raw = call(t, surface, http.MethodGet, path, "")
		}
		var results struct{ Items []struct{ ID string } }
		if err := json.Unmarshal(raw, &results); err != nil {
			t.Fatal(err)
		}
		keys := make([]string, 0, len(results.Items))
		for _, result := range results.Items {
			keys = append(keys, result.ID)
		}
		return keys
	}
	continueWatching := func(t *testing.T, surface string) []byte {
		t.Helper()
		switch surface {
		case "plex":
			return call(t, surface, http.MethodGet, "/hubs/home/continueWatching?count=12", "")
		case "vela":
			raw := call(t, surface, http.MethodGet, "/vela/v0/rows?placement=home", "")
			var page struct {
				Items []struct {
					Purpose frontend.RowPurpose
					Items   json.RawMessage
				}
			}
			if err := json.Unmarshal(raw, &page); err != nil {
				t.Fatal(err)
			}
			for _, row := range page.Items {
				if row.Purpose == frontend.RowContinue {
					return row.Items
				}
			}
			t.Fatalf("Vela Home has no Continue Watching row: %.1500s", raw)
			return nil
		case "jellyfin":
			path := "/jellyfin/UserItems/Resume?limit=12&mediaTypes=Video&userId=" + userID
			return call(t, surface, http.MethodGet, path, "")
		default:
			path := "/emby/Users/" + userID + "/Items/Resume?Limit=12&MediaTypes=Video"
			return call(t, surface, http.MethodGet, path, "")
		}
	}
	check := func(t *testing.T, pending bool) {
		t.Helper()
		if upgrade := store.OnlineUpgrade(ctx, a.db); upgrade.Pending() != pending {
			t.Fatalf("online upgrade pending=%t, want %t: %+v", upgrade.Pending(), pending, upgrade)
		}
		for _, surface := range []string{"plex", "jellyfin", "emby", "vela"} {
			t.Run(surface, func(t *testing.T) {
				wireKey := ids.RatingKeyGUID
				if surface == "plex" {
					wireKey = core.RatingKey.String
				}
				if got := search(t, surface, homeVideoMovieName); slices.Contains(got, wireKey(fixture.movie)) {
					t.Errorf("search exposed the unpublished movie: %v", got)
				}
				if got := search(t, surface, homeVideoShowName); !slices.Contains(got, wireKey(fixture.show)) {
					t.Errorf("search missed the permitted series: %v", got)
				}
				if got := search(t, surface, homeVideoPersonalName); slices.Contains(got, wireKey(fixture.personal)) {
					t.Errorf("global search exposed the personal clip: %v", got)
				}
				deck := string(continueWatching(t, surface))
				if strings.Contains(deck, fmt.Sprintf("%q", wireKey(fixture.movie))) ||
					!strings.Contains(deck, fmt.Sprintf("%q", wireKey(fixture.first))) || strings.Contains(deck, homeVideoPersonalName) {
					t.Errorf("unexpected Continue Watching membership: %.1500s", deck)
				}
			})
		}
		if upgrade := store.OnlineUpgrade(ctx, a.db); upgrade.Pending() != pending {
			t.Fatalf("client requests changed online upgrade pending state: %+v", upgrade)
		}
	}
	t.Run("pending", func(t *testing.T) { check(t, true) })
	if err := store.FinishOnlineUpgrade(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	t.Run("ready", func(t *testing.T) { check(t, false) })
}
