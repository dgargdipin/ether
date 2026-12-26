package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perfharness"
)

func TestAppleTVNativeMoviesContinuation(t *testing.T) {
	if os.Getenv("ETHER_PERF_APPLE_TV_MOVIES_PROOF") != "1" {
		t.Skip("set ETHER_PERF_APPLE_TV_MOVIES_PROOF=1 to run the Mode 1 Movies fixture proof")
	}
	ctx := t.Context()
	dir := t.TempDir()
	configurePerfScale(t, dir, false, []int{0, 0, 0})
	scale := perfharness.SmallScale.WithSharedCatalogue(perfharness.SmallScale)
	viewers, _ := seedPerfScale(t, ctx, dir, "apple-tv-movies", scale, false, nil)
	opts := Options{DataDir: dir, CatalogNow: perfGateNow, fixtureNow: perfGateNow, Logger: discardLog()}
	a, err := New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := publishPerfPluginShelfFixture(ctx, a, dir, viewers, 1); err != nil {
		t.Fatal(err)
	}
	if err := pinPerfMoviesContinuation(ctx, a); err != nil {
		t.Fatal(err)
	}
	a.catalog.FreezeCacheMinute()
	if _, err := a.catalog.RebuildRank(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{-1, viewers[0].ID} {
		u := &core.User{ID: id}
		if id > 0 {
			u, err = a.users.ActiveUser(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := a.personalize.Rebuild(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	a.Close()
	a, err = New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.catalog.FreezeCacheMinute()
	if _, err := perfharness.PublishPluginShelfFixture(ctx, a.pluginsRT.kindCatalog, dir); err != nil {
		t.Fatal(err)
	}
	steps := make(map[string]perfharness.Step)
	for _, client := range perfharness.Only(perfharness.Clients(), []string{"plex-appletv"}) {
		for _, step := range client.Steps {
			steps[step.Name] = step
		}
	}
	type item struct {
		Key  string `json:"ratingKey"`
		Type string `json:"type"`
	}
	type hub struct {
		ID    string `json:"hubIdentifier"`
		Key   string `json:"key"`
		More  bool   `json:"more"`
		Total int    `json:"totalSize"`
	}
	type response struct {
		MediaContainer struct {
			Hub      []hub
			Metadata []item
		}
	}
	for _, v := range viewers[:2] {
		t.Run(fmt.Sprintf("viewer-%d", v.ID), func(t *testing.T) {
			get := func(path string, budget time.Duration) []byte {
				t.Helper()
				if !a.quiesce(ctx, 30*time.Second) {
					t.Fatal("fixture background work did not settle")
				}
				r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
				r.Header.Set("Accept", "application/json")
				r.Header.Set("X-Plex-Product", "Plex for Apple TV")
				r.Header.Set("X-Plex-Version", "8.40")
				r.Header.Set("X-Plex-Platform", "tvOS")
				r.Header.Set("X-Plex-Platform-Version", "18.0")
				r.Header.Set("X-Plex-Device", "Apple TV")
				r.Header.Set("X-Plex-Device-Name", "etherperf")
				r.Header.Set("X-Plex-Client-Identifier", fmt.Sprintf("etherperf-plex-for-apple-tv-%d", v.ID))
				r.Header.Set("X-Plex-Provides", "player,controller")
				r.Header.Set("X-Plex-Token", v.PlexToken)
				rec := httptest.NewRecorder()
				start := time.Now()
				a.Handler().ServeHTTP(rec, r)
				elapsed := time.Since(start)
				partial := rec.Header().Get("X-Ether-Home-Partial")
				t.Logf("%s status=%d partial=%q latency=%s budget=%s", path, rec.Code, partial, elapsed, budget)
				if rec.Code != http.StatusOK || partial != "" || elapsed > budget {
					t.Fatalf("%s did not meet status, completeness or latency budget", path)
				}
				return rec.Body.Bytes()
			}
			vars := map[string]string{"hubMore": "/hubs/items/plugin:fixture:stale", "hubMoreP2": "/hubs/items/plugin:fixture:stale"}
			cold := perfharness.Budgets["home"].Cold
			sections, movies := steps["/library/sections"], steps["/hubs/sections/movies"]
			sections.Discover(vars, get(sections.Path, cold))
			if vars["movieSection"] == "" {
				t.Fatal("missing Movies section")
			}
			body := get(strings.ReplaceAll(movies.Path, "{movieSection}", vars["movieSection"]), cold)
			var discovered response
			if err := json.Unmarshal(body, &discovered); err != nil {
				t.Fatal(err)
			}
			for _, h := range discovered.MediaContainer.Hub {
				t.Logf("advertised id=%s key=%s more=%t total=%d", h.ID, h.Key, h.More, h.Total)
			}
			perfharness.DiscoverFullPlexHubPages(vars, body)
			seen := map[string]bool{}
			var shelf string
			for i, key := range []string{"hubMore", "hubMoreP2"} {
				path := vars[key]
				link, err := url.Parse(path)
				if err != nil || path == "" || link.Query().Get("X-Plex-Container-Start") != fmt.Sprint(i*24) || link.Query().Get("X-Plex-Container-Size") != "24" {
					t.Fatalf("invalid native Movies continuation page %d: %q", i+1, path)
				}
				advertised := false
				for _, h := range discovered.MediaContainer.Hub {
					if h.More && (strings.HasPrefix(h.ID, "movie.") || strings.HasPrefix(h.Key, "/library/collections/")) && (i == 0 || shelf == h.ID) {
						original, err := url.Parse(h.Key)
						if err == nil && original.Path == link.Path {
							shelf, advertised = h.ID, true
							break
						}
					}
				}
				if !advertised {
					t.Fatalf("continuation does not match the Movies shelf: %q", path)
				}
				var page response
				if err := json.Unmarshal(get(path, cold), &page); err != nil {
					t.Fatal(err)
				}
				if len(page.MediaContainer.Metadata) != 24 {
					t.Fatalf("%s listed %d items, want 24", path, len(page.MediaContainer.Metadata))
				}
				for _, item := range page.MediaContainer.Metadata {
					if item.Type != "movie" || item.Key == "" || seen[item.Key] {
						t.Fatalf("invalid or repeated movie on %s: %+v", path, item)
					}
					seen[item.Key] = true
				}
				t.Logf("native shelf=%s page=%d items=24 first=%s last=%s", shelf, i+1, page.MediaContainer.Metadata[0].Key, page.MediaContainer.Metadata[23].Key)
			}
		})
	}
}
