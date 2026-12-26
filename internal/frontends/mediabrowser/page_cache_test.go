package mediabrowser

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestItemsWireCacheExpiresAtRelease(t *testing.T) {
	testItemsWireCache(t, false)
}

func TestItemsWireCacheKeepsUnchangedEvidence(t *testing.T) {
	testItemsWireCache(t, true)
}

func testItemsWireCache(t *testing.T, evidence bool) {
	t.Helper()
	for _, protocol := range []struct {
		name  string
		mount func(context.Context, frontend.Host) (frontend.Instance, error)
	}{
		{"Jellyfin", (Jellyfin{MachineID: "release-cache"}).Mount},
		{"Emby", (Emby{MachineID: "release-cache"}).Mount},
	} {
		for _, scoped := range []bool{false, true} {
			name := protocol.name + "/root"
			if scoped {
				name = protocol.name + "/library"
			}
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				db := store.OpenTest(t)
				now := time.Date(2026, 12, 14, 12, 0, 1, 0, time.UTC)
				release := now.Add(5 * time.Second)
				c, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return now }))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(c.Close)
				for _, stmt := range []string{
					"CREATE TABLE IF NOT EXISTS state_watch_listing(user_id BIGINT PRIMARY KEY, committed BIGINT NOT NULL)",
					"CREATE TABLE IF NOT EXISTS watchlist_items_revision(user_id BIGINT PRIMARY KEY, generation BIGINT NOT NULL)",
				} {
					if _, err := db.ExecContext(ctx, stmt); err != nil {
						t.Fatal(err)
					}
				}
				for n, at := range []time.Time{now.Add(-time.Hour), release} {
					id := int64(n + 1)
					if evidence {
						at = now.Add(-time.Hour)
					}
					if _, err := db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,browsable,released_ts)
						VALUES(?,'movie',?,'Film','film',1,?)`, core.MovieKey(id), id, at.Unix()); err != nil {
						t.Fatal(err)
					}
				}
				record := func(id int64) {
					t.Helper()
					if err := c.RecordConsoleReleaseEvidence(ctx, core.MovieKey(id), core.Release{ID: "release"}, "fixture", "", now.Add(time.Minute).Unix(), 0, -1); err != nil {
						t.Fatal(err)
					}
				}
				if evidence {
					record(1)
				}
				reads := 0
				fallbackReads := 0
				host := frontend.Host{
					Now:           func() time.Time { return now },
					PageFreshness: func() frontend.PageFreshness { return frontend.PageFreshness{Catalog: c.ContentGeneration()} },
					Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
						return &frontend.Viewer{ID: 1, IsOwner: true}, nil
					}},
					Experience: frontendtest.Experience{
						ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
							return []frontend.View{{ID: "1", Type: core.TypeMovie}}, nil
						},
						LibraryItemsFunc: func(ctx context.Context, viewer *frontend.Viewer, _ frontend.Device, _ string, q frontend.ItemQuery) (frontend.Page, error) {
							reads++
							ctx = core.WithCatalogViewer(ctx, viewer)
							query := core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortTitle, Limit: q.Limit}
							if evidence {
								query.Filter.Playable = "yes"
							}
							if scoped {
								return c.Browse(ctx, query)
							}
							return c.BrowseCachedTitleUnion(ctx, query, []core.Filter{query.Filter})
						},
					},
				}
				unrelated := now.Add(time.Second)
				host.BrowseBoundary = func(ctx context.Context, now time.Time) (time.Time, error) {
					fallbackReads++
					if evidence {
						return time.Time{}, nil
					}
					if scoped {
						return c.NextBrowseBoundary(ctx, now, config.Availability{}, false)
					}
					return unrelated, nil
				}
				path := "/Items?Recursive=true&IncludeItemTypes=Movie&Limit=10"
				if scoped {
					parent, err := ids.GUID(ids.View, 1)
					if err != nil {
						t.Fatal(err)
					}
					path += "&ParentId=" + parent
				}
				inst, err := protocol.mount(ctx, host)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = inst.Close(context.Background()) })
				check := func(total, wantReads int) {
					t.Helper()
					w := httptest.NewRecorder()
					r := httptest.NewRequest(http.MethodGet, path, nil)
					r.Header.Set("X-Emby-Token", "grant")
					inst.Handler().ServeHTTP(w, r)
					var page struct {
						Items            []json.RawMessage
						TotalRecordCount int
					}
					if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK ||
						page.TotalRecordCount != total || len(page.Items) != total || reads != wantReads {
						t.Fatalf("at %v: status %d, total %d, rows %d, reads %d, want total %d and %d reads: %v (%s)",
							now, w.Code, page.TotalRecordCount, len(page.Items), reads, total, wantReads, err, w.Body.String())
					}
				}
				check(1, 1)
				if evidence {
					for i := 0; i < 8; i++ {
						now = now.Add(10 * time.Second)
						record(1)
						check(1, 1)
					}
					record(2)
				} else {
					now = release.Add(-time.Second)
					check(1, 1)
					now = release
				}
				check(2, 2)
				check(2, 2)
				wantFallbackReads := 0
				if scoped {
					wantFallbackReads = 2
				}
				if fallbackReads != wantFallbackReads {
					t.Fatalf("fallback probes = %d, want %d", fallbackReads, wantFallbackReads)
				}
			})
		}
	}
}

func TestBrowsePageCacheFollowsFreshness(t *testing.T) {
	name := "First"
	revoked := false
	var gen uint64
	experience := frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
		return frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "movie", Title: name}}, nil
	}}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		if revoked {
			return nil, errors.New("revoked")
		}
		return &frontend.Viewer{ID: 1}, nil
	}}
	inst, err := (Jellyfin{MachineID: "cache"}).Mount(context.Background(), frontend.Host{
		Identity: identity, Experience: experience,
		PageFreshness: func() frontend.PageFreshness { return frontend.PageFreshness{Catalog: gen} },
	})
	if err != nil {
		t.Fatal(err)
	}
	path := "/Items/" + ids.RatingKeyGUID(5)
	get := func(match string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-Emby-Token", "grant")
		if match != "" {
			r.Header.Set("If-None-Match", match)
		}
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	first := get("")
	if first.Code != 200 || !strings.Contains(first.Body.String(), "First") || first.Header().Get("ETag") != "" {
		t.Fatal(first.Code, first.Header().Get("ETag"), first.Body.String())
	}
	name = "Second"
	cached := get("")
	if cached.Code != 200 || !strings.Contains(cached.Body.String(), "First") {
		t.Fatal(cached.Code, cached.Body.String())
	}
	conditional := get(`"stale-validator"`)
	if conditional.Code != http.StatusOK || !strings.Contains(conditional.Body.String(), "First") || conditional.Header().Get("ETag") != "" {
		t.Fatal(conditional.Code, conditional.Body.String())
	}
	revoked = true
	if denied := get(""); denied.Code != http.StatusUnauthorized {
		t.Fatalf("revoked cached response: %d", denied.Code)
	}
	revoked = false
	gen++
	fresh := get("")
	if fresh.Code != 200 || !strings.Contains(fresh.Body.String(), "Second") {
		t.Fatal(fresh.Code, fresh.Body.String())
	}
}

type cachedDetailWarmSessions struct {
	baseSessions
	warmed chan frontend.RatingKey
}

func (s cachedDetailWarmSessions) WarmDetail(_ context.Context, req frontend.PlanRequest) bool {
	s.warmed <- req.Item
	return true
}

// Jellyfin Web fetches the detail page again right before Play. A cached copy
// must still start the play warm-up, without another catalogue read and
// without changing the response; pages the handler did not warm stay quiet.
func TestCachedDetailPageStillWarmsPlayback(t *testing.T) {
	var items atomic.Int64
	experience := frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
		items.Add(1)
		typ := frontend.TypeMovie
		if req.Key == 6 {
			typ = frontend.TypeShow
		}
		return frontend.ItemDetail{Title: frontend.Title{Key: req.Key, Type: typ, Title: "Cached"}}, nil
	}}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		return &frontend.Viewer{ID: 1}, nil
	}}
	sessions := cachedDetailWarmSessions{warmed: make(chan frontend.RatingKey, 8)}
	inst, err := (Jellyfin{MachineID: "cache-warm"}).Mount(context.Background(), frontend.Host{
		Identity: identity, Experience: experience, Sessions: sessions, Capabilities: frontendtest.Capabilities{},
		PageFreshness: func() frontend.PageFreshness { return frontend.PageFreshness{Catalog: 1} },
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func(key frontend.RatingKey) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/Items/"+ids.RatingKeyGUID(key), nil)
		r.Header.Set("X-Emby-Token", "grant")
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	expectWarm := func(want frontend.RatingKey) {
		t.Helper()
		select {
		case got := <-sessions.warmed:
			if got != want {
				t.Fatalf("warmed %d, want %d", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("detail warm-up for %d never started", want)
		}
	}
	first := get(5)
	if first.Code != http.StatusOK {
		t.Fatal(first.Code, first.Body.String())
	}
	expectWarm(5)
	cached := get(5)
	if cached.Code != http.StatusOK || cached.Body.String() != first.Body.String() || cached.Header().Get("Content-Type") != first.Header().Get("Content-Type") {
		t.Fatalf("cached detail changed: %d %q", cached.Code, cached.Body.String())
	}
	if n := items.Load(); n != 1 {
		t.Fatalf("cached detail read the catalogue again: %d item reads", n)
	}
	expectWarm(5)

	if show := get(6); show.Code != http.StatusOK {
		t.Fatal(show.Code, show.Body.String())
	}
	if show := get(6); show.Code != http.StatusOK {
		t.Fatal(show.Code, show.Body.String())
	}
	if n := items.Load(); n != 2 {
		t.Fatalf("show detail item reads = %d, want 2", n)
	}
	select {
	case got := <-sessions.warmed:
		t.Fatalf("series detail warmed %d", got)
	case <-time.After(100 * time.Millisecond):
	}
}
