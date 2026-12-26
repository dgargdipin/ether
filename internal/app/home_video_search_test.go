package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHomeVideoLibrarySearchDuringStoredLexiconFill(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppOwnerWith(t, Options{
		fixtureDisableAvailability: true, fixtureDisablePluginScheduler: true,
		fixtureDisablePluginWriteChunkBudget: true,
	})
	a.catalog.SetTMDB(searchDown{})
	if store.DialectOf(a.db) == store.Postgres {
		a.catalog.RunPostgresStoredLexicon(ctx)
	}
	if err := store.FinishOnlineUpgrade(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	home, err := a.libraries.Create(ctx, "Fixture Home Videos", core.TypeHomeVideo, nil, "",
		libraries.DefaultCataloguePresentations(core.TypeHomeVideo), libraries.WithCatalogueSources([]string{}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.localMediaService().CreateRoot(ctx, home.ID, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	installHomeVideoSearchKinds(t, a)

	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	device := core.Device{ID: "home-video-search"}
	vela, err := a.frontends.registry.Mount(ctx, "vela")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.frontends.registry.Unmount(ctx, "vela") })
	jellyfin, err := a.frontends.registry.Mount(ctx, "jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.frontends.registry.Unmount(ctx, "jellyfin") })
	velaToken, err := grants.Issue(ctx, owner.ID, nil, "vela", device)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grants.IssueRefresh(ctx, "vela", velaToken, device); err != nil {
		t.Fatal(err)
	}
	jellyfinToken, err := grants.Issue(ctx, owner.ID, nil, "jellyfin", device)
	if err != nil {
		t.Fatal(err)
	}

	const film = "Copper Astrolabe"
	title := core.Title{Key: core.MovieKey(71234), Type: core.TypeMovie, Title: film,
		Released: time.Unix(1_600_000_000, 0), HomeReleased: time.Unix(1_601_000_000, 0), ContentRating: "PG"}
	if _, err := a.db.ExecContext(ctx, "UPDATE catalog_search_lexicon_progress SET pending=1 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if err := a.catalog.UpsertDetailedTitle(ctx, title); err != nil {
		t.Fatal(err)
	}
	var generation int
	for _, ready := range []bool{false, true} {
		t.Run(map[bool]string{false: "building", true: "ready"}[ready], func(t *testing.T) {
			if ready {
				if store.DialectOf(a.db) == store.Postgres {
					a.catalog.RunPostgresStoredLexicon(ctx)
				} else {
					if err := catalog.BackfillSQLiteStoredSearch(ctx, a.db, []catalog.StoredSearchWrite{{Key: title.Key, Title: film}}); err != nil {
						t.Fatal(err)
					}
					if _, err := a.db.ExecContext(ctx, "UPDATE catalog_search_lexicon_progress SET pending=0 WHERE id=1"); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got, err := a.catalog.StoredSearchReady(ctx); err != nil || got != ready {
				t.Fatalf("stored search readiness = %v, %v; want %v", got, err, ready)
			}
			for _, hidden := range []bool{false, true} {
				t.Run(map[bool]string{false: "movies_visible", true: "movies_hidden"}[hidden], func(t *testing.T) {
					if err := a.libraries.SetHidden(ctx, core.LibraryMovies, hidden); err != nil {
						t.Fatal(err)
					}
					for _, query := range []string{film, "zzqzxqjxqzz"} {
						wantFilm := !hidden && query == film
						assertFilm := func(surface string, w *httptest.ResponseRecorder, want bool) {
							t.Helper()
							type hit struct{ Name, Title string }
							var response struct{ Items, SearchHints []hit }
							decodeErr := json.Unmarshal(w.Body.Bytes(), &response)
							found := false
							for _, item := range append(response.Items, response.SearchHints...) {
								found = found || item.Name == film || item.Title == film
							}
							if w.Code != http.StatusOK || decodeErr != nil || found != want ||
								(query != film && len(response.Items)+len(response.SearchHints) != 0) {
								t.Fatalf("%s query %q returned HTTP %d, want film=%t: %s", surface, query, w.Code, want, w.Body.String())
							}
						}
						requestCtx, timing := perftrace.WithCatalogueTiming(ctx)
						requestCtx, finish := perftrace.WithCatalogueBranch(requestCtx, "vela_search")
						generation++
						body := fmt.Sprintf(`{"query":%q,"mode":"fast","generation":%d,"limit":20}`, query, generation)
						req := httptest.NewRequestWithContext(requestCtx, http.MethodPost, "/vela/v0/search", strings.NewReader(body))
						req.Header.Set("Content-Type", "application/json")
						req.Header.Set("Authorization", "Bearer "+velaToken)
						req.Header.Set("X-Vela-Device-Id", device.ID)
						w := httptest.NewRecorder()
						vela.Handler().ServeHTTP(w, req)
						finish()
						assertFilm("Vela", w, wantFilm)
						_, phases := timing.Snapshot()
						// Empty admitted results can skip the stored page SELECT.
						_, usedStored := phases["vela_search_source_policy"]
						if usedStored != ready {
							t.Fatalf("mounted Vela selected stored search=%t with readiness=%t: %v", usedStored, ready, phases)
						}

						req = httptest.NewRequest(http.MethodGet, "/Search/Hints?IncludePeople=false&Limit=20&SearchTerm="+url.QueryEscape(query), nil)
						req.Header.Set("X-Emby-Token", jellyfinToken)
						w = httptest.NewRecorder()
						jellyfin.Handler().ServeHTTP(w, req)
						assertFilm("Jellyfin", w, wantFilm)

						path := fmt.Sprintf("/api/libraries/%d/items?q=%s", home.ID, url.QueryEscape(query))
						assertFilm("Console Home Videos", doAdminAPI(t, a, http.MethodPost, path, ""), false)
					}
				})
			}
		})
	}
}

func installHomeVideoSearchKinds(t *testing.T, a *App) {
	t.Helper()
	ctx := t.Context()
	const manifest = `{
		"id":"community.example.search-kinds","version":"1.0.0","name":"Fixture Search Kinds",
		"ether":{"protocol":1,"kind":"content","summary":"Fixture plugin libraries",
		"runtime":{"kind":"hosted","entry":"plugin.js"},"capabilities":["catalog_provider","kind_resolver"],
		"contributes":{"mediaKinds":[
			{"key":"clips","label":"Clips","media":"video","library":{"name":"Fixture Clips"},
			 "levels":[{"key":"clip","label":"Clip","playable":true}],"browse":{"search":true},"sync":{"mode":"push"}},
			{"key":"music","label":"Music","media":"music","library":{"name":"Fixture Music"},
			 "levels":[{"key":"track","label":"Track","role":"track","playable":true}],"browse":{"search":true},"sync":{"mode":"push"}},
			{"key":"books","label":"Books","media":"book","library":{"name":"Fixture Books"},
			 "levels":[{"key":"book","label":"Book","role":"book","playable":true}],"browse":{"search":true},"sync":{"mode":"push"}}
		]}}
	}`
	mgr := a.pluginsRT.mgr
	preview, err := mgr.PreviewInstall(ctx, plugins.Source{
		Kind: "studio", Manifest: []byte(manifest),
		Files: map[string][]byte{"plugin.js": []byte(`function handle() { return {status: 200, body: {status: "ok"}}; }`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []struct{ key, level, title string }{
		{"clips", "clip", "Marble corridor"},
		{"music", "track", "Lake harmony"},
		{"books", "book", "Winter journal"},
	} {
		if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, rec.ID, kind.key, []core.KindItem{
			{ID: kind.level, Level: kind.level, Title: kind.title, Playable: true},
		}); err != nil {
			t.Fatal(err)
		}
	}
}
