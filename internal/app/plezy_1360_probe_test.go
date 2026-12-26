package app

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mbconform "github.com/braedonsaunders/ether/internal/conform/mediabrowser"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

// The normal regression exercises the 13,200-title fixture. Set
// ETHER_SEARCH_SCALE=1 to compare three sizes and sweep client request shapes.
// TMPDIR controls where their SQLite databases are created.
func TestPlezyMixedSearch(t *testing.T) {
	traceSQL := os.Getenv("ETHER_SEARCH_SQL") == "1"
	if traceSQL {
		store.CaptureCallSites(true)
		defer store.CaptureCallSites(false)
		store.SetCallSiteDepth(6)
		defer store.SetCallSiteDepth(1)
	}
	profiles := filepath.Join("..", "conform", "profiles", "jellyfin")
	protocol, err := mbconform.Load("jellyfin", profiles)
	if err != nil {
		t.Fatal(err)
	}
	requests := protocol.Corpus("plezy")
	if len(requests) != 1 {
		t.Fatal("expected the reported Plezy search request")
	}
	plezyPath := requests[0].Path
	scales := []int{1200}
	if os.Getenv("ETHER_SEARCH_SCALE") == "1" {
		scales = []int{400, 1200, 2400}
	}
	for _, shows := range scales {
		t.Run(fmt.Sprint(shows), func(t *testing.T) {
			a := setupTestApp(t, true)
			ctx := context.Background()
			if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
				t.Fatal(err)
			}
			owner, err := a.users.Owner(ctx)
			if err != nil {
				t.Fatal(err)
			}
			grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
			if err != nil {
				t.Fatal(err)
			}
			a.catalog.SetTMDB(searchDown{})
			seedMixedSearch(t, a, ctx, shows)

			for _, surface := range []string{"jellyfin", "emby", "plex", "vela"} {
				instance, mounted := a.frontends.registry.Instance(core.Protocol(surface))
				if !mounted {
					instance, err = a.frontends.registry.Mount(ctx, core.Protocol(surface))
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { a.frontends.registry.Unmount(ctx, core.Protocol(surface)) })
				}
				mountPrefix := ""
				if surface == "jellyfin" || surface == "emby" {
					mountPrefix = "/" + surface
				}
				handler := a.frontends.control.listeners.observe(core.Protocol(surface), mountPrefix, instance.Handler(), nil)
				device := core.Device{ID: "search-replay"}
				token, err := grants.Issue(ctx, owner.ID, nil, surface, device)
				if err != nil {
					t.Fatal(err)
				}
				run := func(name, method, path, body string) (*httptest.ResponseRecorder, *store.QueryStats) {
					t.Helper()
					reqCtx, stats := store.WithQueryStats(ctx)
					r := httptest.NewRequest(method, mountPrefix+path, strings.NewReader(body)).WithContext(reqCtx)
					r.RemoteAddr = "192.0.2.20:1234"
					r.Header.Set("Accept", "application/json")
					r.Header.Set("Content-Type", "application/json")
					switch surface {
					case "plex":
						r.Header.Set("X-Plex-Token", "owner-token")
						r.Header.Set("X-Plex-Client-Identifier", device.ID)
					case "vela":
						r.Header.Set("Authorization", "Bearer "+token)
						r.Header.Set("X-Vela-Device-Id", device.ID)
					default:
						r.Header.Set("Authorization", `MediaBrowser Client="Plezy", DeviceId="`+device.ID+`", Token="`+token+`"`)
					}
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, r)
					t.Logf("%s/%s titles=%d status=%d queries=%d rows=%d", surface, name, shows*11, w.Code, stats.Queries(), stats.Rows())
					if traceSQL && surface == "jellyfin" && strings.HasPrefix(name, "plezy") {
						for _, st := range stats.Statements() {
							t.Logf("SQL %d/%d %s %s", st.Count, st.Rows, st.Site, strings.Join(strings.Fields(st.SQL), " "))
						}
					}
					if w.Code != http.StatusOK {
						t.Errorf("%s %s returned %d: %s", method, path, w.Code, w.Body)
					}
					return w, stats
				}
				if surface == "jellyfin" || surface == "emby" {
					w, stats := run("plezy", requests[0].Method, plezyPath, "")
					samples := map[string]*store.QueryStats{"first": stats}
					if surface == "jellyfin" {
						var keys []core.RatingKey
						for id := int64(1); id <= 200; id++ {
							keys = append(keys, core.ShowKey(id), core.EpisodeKey(id, 1, 1))
						}
						a.catalog.PreloadStored(ctx, keys)
						_, warm := run("plezy-warm", requests[0].Method, plezyPath, "")
						a.catalog.ClearTitleSnapshots()
						_, cold := run("plezy-cold", requests[0].Method, plezyPath, "")
						samples["warm"], samples["cold"] = warm, cold
					}
					var result struct {
						Items []struct{ Name, Type string }
					}
					if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
						t.Fatal(err)
					}
					if len(result.Items) != 100 || result.Items[0].Name != "Loudermilk" || result.Items[0].Type != "Series" || result.Items[1].Type != "Episode" {
						t.Fatalf("expected Loudermilk followed by episodes, got %d items", len(result.Items))
					}
					// Bound statements and returned DB rows independently of
					// library size. The ceiling allows 100 distinct parent
					// shows on a rendered page as well as the candidate facts.
					for name, work := range samples {
						if work.Queries() > 100 || work.Rows() > 3200 {
							t.Errorf("%s mixed search exceeded DB budget: %d statements, %d rows", name, work.Queries(), work.Rows())
						}
					}
					if shows > 400 {
						run("plezy-broad", http.MethodGet, strings.Replace(plezyPath, "loudermilk", "Fixture+Episode", 1), "")
					}
				}
				if shows >= 1200 && surface == "jellyfin" {
					paths := mixedSearchJellyfinRequests(protocol)
					w, stats := run("web-tv-library", http.MethodGet, paths["web-tv-library"], "")
					var result struct{ Items []json.RawMessage }
					if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result.Items) != 100 {
						t.Errorf("scoped search returned %d items: %v", len(result.Items), err)
					}
					if stats.Queries() > 180 || stats.Rows() > 4000 {
						t.Errorf("scoped search exceeded DB budget: %d statements, %d rows", stats.Queries(), stats.Rows())
					}
				}
				if shows < 1200 || os.Getenv("ETHER_SEARCH_SCALE") != "1" {
					continue
				}
				switch surface {
				case "jellyfin":
					paths := mixedSearchJellyfinRequests(protocol)
					delete(paths, "web-tv-library")
					for _, name := range slices.Sorted(maps.Keys(paths)) {
						run(name, http.MethodGet, paths[name], "")
					}
				case "emby":
					run("items", http.MethodGet, "/Items?SearchTerm=loudermilk&IncludeItemTypes=Movie,Series&Limit=24&Recursive=true", "")
					run("hints", http.MethodGet, "/Search/Hints?SearchTerm=loudermilk&Limit=24&IncludePeople=true", "")
				case "plex":
					for _, path := range []string{"/hubs/search", "/search", "/library/search"} {
						run(strings.TrimPrefix(path, "/"), http.MethodGet, path+"?query=loudermilk&limit=30", "")
					}
					run("library/search-episodes", http.MethodGet, "/library/search?query=loudermilk&limit=30&searchTypes=episodes", "")
				case "vela":
					for _, mode := range []string{"fast", "auto", "typeahead"} {
						run(mode, http.MethodPost, "/vela/v0/search", fmt.Sprintf(`{"query":"loudermilk","mode":%q,"limit":24,"intent":"typing","generation":1,"idempotencyKey":"search-replay"}`, mode))
					}
				}
			}
		})
	}
}

func seedMixedSearch(t *testing.T, a *App, ctx context.Context, shows int) {
	t.Helper()
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// Use the real SQLite table and its index triggers in one transaction.
	// Fixture creation does not exercise per-title provider import hooks.
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO catalog_titles
		(key,type,title,sort_title,show_key,show_title,tmdb_id,season,episode,released_ts,browsable,popularity)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	insert := func(key core.RatingKey, kind core.MediaType, title string, parent core.RatingKey, series string, tmdb int64, season, episode int, browse bool, popularity float64) {
		t.Helper()
		if _, err := stmt.ExecContext(ctx, key, kind, title, title, parent, series, tmdb, season, episode, released, browse, popularity); err != nil {
			t.Fatal(err)
		}
	}
	for n := int64(1); n <= int64(shows); n++ {
		key := core.ShowKey(n)
		name := fmt.Sprintf("Fixture Series %d", n)
		if n == 1 {
			name = "Loudermilk"
		}
		insert(key, core.TypeShow, name, 0, "", n, 0, 0, true, 0)
		insert(core.SeasonKey(n, 1), core.TypeSeason, "Season 1", key, name, 0, 1, 0, false, 0)
		for e := 1; e <= 9; e++ {
			title := fmt.Sprintf("Fixture Episode %d", e)
			if e == 1 && n <= 400 {
				title = "Remember Loudermilk"
			}
			insert(core.EpisodeKey(n, 1, e), core.TypeEpisode, title, key, name, 0, 1, e, false, float64(401-n))
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := a.catalog.PrepareSearch(ctx); err != nil {
		t.Fatal(err)
	}
}

func mixedSearchJellyfinRequests(protocol *mbconform.Protocol) map[string]string {
	const term = "SearchTerm=loudermilk"
	const fields = "&Fields=PrimaryImageAspectRatio,CanDelete,MediaSourceCount&EnableTotalRecordCount=false&ImageTypeLimit=1"
	items := "/Items?" + term + "&Recursive=true"
	view, _ := ids.GUID(ids.View, int64(core.LibraryShows))
	requests := map[string]string{
		"web-tv-library":  items + "&ParentId=" + view + "&IncludeItemTypes=Series,Episode&Limit=100&IsMissing=false" + fields,
		"web-programs":    items + "&IncludeItemTypes=LiveTvProgram&Limit=100" + fields,
		"findroid":        items + "&IncludeItemTypes=Movie,Series",
		"web-all":         items + "&IncludeItemTypes=Movie,Series,Episode,Playlist,MusicAlbum,Audio,TvChannel,PhotoAlbum,Photo,AudioBook,Book,BoxSet&Limit=100&IsMissing=false" + fields,
		"web-video":       items + "&MediaTypes=Video&ExcludeItemTypes=Movie,Episode,TvChannel&Limit=100" + fields,
		"web-people":      "/Persons?" + term + "&ExcludePersonTypes=Artist,AlbumArtist&Limit=100" + fields,
		"web-artists":     "/Persons?" + term + "&PersonTypes=Artist,AlbumArtist&Limit=100" + fields,
		"web-studios":     "/Studios?" + term + "&Limit=100" + fields,
		"swiftfin-people": "/Persons?" + term + "&Limit=20",
	}
	for _, kind := range []string{"Movie", "Series", "BoxSet,UserView", "Episode", "MusicVideo", "Video", "LiveTvProgram", "TvChannel", "MusicArtist"} {
		requests["swiftfin-"+kind] = items + "&IncludeItemTypes=" + kind + "&SortBy=Name&SortOrder=Ascending&Limit=20"
	}
	for _, captured := range protocol.Corpus("infuse-jellyfin") {
		if strings.Contains(captured.Path, "searchTerm=Sintel") {
			path, _, _ := strings.Cut(captured.Path, "&userId=")
			requests["infuse-"+strings.TrimPrefix(strings.SplitN(path, "?", 2)[0], "/")] = strings.Replace(path, "Sintel", "loudermilk", 1)
		}
	}
	return requests
}
