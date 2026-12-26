package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func titleDetailRecord(id, name, version, route string, enabled, shadow bool) plugins.Record {
	return plugins.Record{
		ID:      id,
		Name:    name,
		Version: version,
		Enabled: enabled,
		Shadow:  shadow,
		Manifest: plugins.Manifest{
			ID:      id,
			Name:    name,
			Version: version,
			Ether: &plugins.EtherBlock{
				Capabilities: []plugins.Capability{plugins.CapUI},
				Contributes: plugins.Contributes{
					Slots: []plugins.SlotMeta{{
						Slot:  "title.detail",
						Key:   "detail",
						Label: name,
						Route: route,
					}},
				},
			},
		},
	}
}

func detailJSON(t *testing.T, d frontend.TitleDetail) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"detail": d})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newTestTitleDetailCache(now *time.Time, call func(context.Context, string, plugins.Request) (plugins.Response, error)) (*titleDetailCache, *sync.WaitGroup) {
	var wg sync.WaitGroup
	c := newTitleDetailCache(nil, nil, func() time.Time { return *now })
	c.call = call
	c.start = func(fn func(context.Context)) bool {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn(context.Background())
		}()
		return true
	}
	return c, &wg
}

func TestBoundTitleDetailCategoriesAndFields(t *testing.T) {
	in := make([]frontend.TitleDetailCategory, 20)
	for i := range in {
		in[i] = frontend.TitleDetailCategory{
			Key:      strings.Repeat("k", 200),
			Name:     " Cat ",
			Severity: strings.Repeat("s", 100),
			Items:    make([]frontend.TitleDetailItem, 30),
		}
		for j := range in[i].Items {
			in[i].Items[j].Text = strings.Repeat("x", 1500)
		}
	}
	in[0].Name = "  "
	detail, ok := boundTitleDetail(frontend.TitleDetail{
		Key:        "  " + strings.Repeat("d", 200) + "  ",
		Title:      "  " + strings.Repeat("t", 200) + "  ",
		Summary:    strings.Repeat("m", 1500),
		Source:     strings.Repeat("r", 200),
		UpdatedAt:  strings.Repeat("u", 100),
		Categories: in,
	})
	if !ok {
		t.Fatalf("expected valid bounded detail")
	}
	if len([]rune(detail.Key)) != maxTitleDetailShortText {
		t.Fatalf("key length = %d, want %d", len([]rune(detail.Key)), maxTitleDetailShortText)
	}
	if len([]rune(detail.Title)) != maxTitleDetailShortText {
		t.Fatalf("title length = %d, want %d", len([]rune(detail.Title)), maxTitleDetailShortText)
	}
	if len([]rune(detail.Summary)) != maxTitleDetailSummaryText {
		t.Fatalf("summary length = %d, want %d", len([]rune(detail.Summary)), maxTitleDetailSummaryText)
	}
	if len([]rune(detail.Source)) != maxTitleDetailShortText {
		t.Fatalf("source length = %d, want %d", len([]rune(detail.Source)), maxTitleDetailShortText)
	}
	if len([]rune(detail.UpdatedAt)) != maxTitleDetailTagText {
		t.Fatalf("updatedAt length = %d, want %d", len([]rune(detail.UpdatedAt)), maxTitleDetailTagText)
	}
	if len(detail.Categories) != maxTitleDetailCategories {
		t.Fatalf("categories = %d, want %d (blank leading category should not reduce cap)", len(detail.Categories), maxTitleDetailCategories)
	}
	total := 0
	for _, c := range detail.Categories {
		if c.Name != "Cat" {
			t.Fatalf("name not trimmed or blank kept: %q", c.Name)
		}
		if len([]rune(c.Key)) != maxTitleDetailShortText {
			t.Fatalf("category key length = %d, want %d", len([]rune(c.Key)), maxTitleDetailShortText)
		}
		if len([]rune(c.Severity)) != maxTitleDetailTagText {
			t.Fatalf("category severity length = %d, want %d", len([]rune(c.Severity)), maxTitleDetailTagText)
		}
		for _, it := range c.Items {
			if n := len([]rune(it.Text)); n != maxTitleDetailItemText {
				t.Fatalf("item length %d, want %d", n, maxTitleDetailItemText)
			}
		}
		total += len(c.Items)
	}
	if total != maxTitleDetailItems {
		t.Fatalf("items = %d, want %d", total, maxTitleDetailItems)
	}
	// Categories after the 200-item budget remain present with empty items.
	if len(detail.Categories[maxTitleDetailCategories-1].Items) != 0 {
		t.Fatalf("last category should have 0 items once budget is exhausted")
	}
}

func TestSurfaceTitleDetailsSkipsWithoutPluginsOrIDs(t *testing.T) {
	v := &core.Viewer{}
	if got, pending := (surfaceTitleDetails{}).TitleDetails(context.Background(), v, core.Title{Type: core.TypeMovie, IDs: core.IDs{TMDB: 550}}); got != nil || pending {
		t.Fatalf("nil app returned %v", got)
	}
	if got, pending := (surfaceTitleDetails{app: &App{}}).TitleDetails(context.Background(), v, core.Title{Type: core.TypeEpisode, IDs: core.IDs{TMDB: 550}}); got != nil || pending {
		t.Fatalf("episode returned %v", got)
	}
}

func TestTitleDetailCacheReturnsImmediatelyAndServesNextOpen(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	started := make(chan plugins.Request, 1)
	release := make(chan struct{})
	var calls atomic.Int32

	c, wg := newTestTitleDetailCache(&now, func(ctx context.Context, pluginID string, req plugins.Request) (plugins.Response, error) {
		calls.Add(1)
		if !req.TitleDetail {
			t.Errorf("expected TitleDetail request flag")
		}
		if _, has := req.Query["cacheOnly"]; has {
			t.Errorf("background lookup must not send cacheOnly")
		}
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			t.Errorf("background lookup missing deadline")
		}
		started <- req
		<-release
		return plugins.Response{
			Status: http.StatusOK,
			Body: detailJSON(t, frontend.TitleDetail{
				Key:        "notes",
				Title:      "Title Notes",
				Categories: []frontend.TitleDetailCategory{{Key: "c1", Name: "Category 1", Severity: "Low", Items: []frontend.TitleDetailItem{{Text: "Detail line"}}}},
			}),
		}, nil
	})
	c.syncRecord(context.Background(), nil, titleDetailRecord("p.one", "One", "1.0.0", "/ether/detail/notes", true, false))

	viewer := &core.Viewer{ID: 1}
	movie := core.Title{Type: core.TypeMovie, Title: "Example Movie", Year: 2024, IDs: core.IDs{TMDB: 550, IMDB: "tt0137523"}}

	// First open must return immediately with nil even while the plugin call is blocked.
	if got, pending := c.TitleDetails(viewer, movie); len(got) != 0 || !pending {
		t.Fatalf("first open returned %v, want empty", got)
	}
	req := <-started
	if req.Path != "/ether/detail/notes" || req.Query["type"] != "movie" || req.Query["title"] != "Example Movie" || req.Query["year"] != "2024" || req.Query["imdbId"] != "tt0137523" || req.Query["tmdbId"] != "550" {
		t.Fatalf("unexpected request: %+v", req)
	}

	// Second open while still in flight deduplicates and still returns immediately.
	if got, pending := c.TitleDetails(viewer, movie); len(got) != 0 || !pending {
		t.Fatalf("second open while in flight returned %v, want empty", got)
	}
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 (deduplicated)", calls.Load())
	}

	// Third open (fresh cache hit) returns cached detail and starts zero plugin calls.
	got, _ := c.TitleDetails(viewer, movie)
	wg.Wait()
	if len(got) != 1 || got[0].Title != "Title Notes" {
		t.Fatalf("cached open returned %+v", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("fresh hit triggered extra calls: %d", calls.Load())
	}

	// Mutating returned slice must not corrupt cached entry.
	got[0].Categories[0].Name = "Mutated"
	again, _ := c.TitleDetails(viewer, movie)
	if again[0].Categories[0].Name != "Category 1" {
		t.Fatalf("cache entry mutated through caller slice: %q", again[0].Categories[0].Name)
	}
}

func TestTitleDetailCacheStaleServesCachedAndRefreshesInBackground(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	var version atomic.Int32
	version.Store(1)

	c, wg := newTestTitleDetailCache(&now, func(_ context.Context, _ string, _ plugins.Request) (plugins.Response, error) {
		v := version.Load()
		return plugins.Response{
			Status: http.StatusOK,
			Body: detailJSON(t, frontend.TitleDetail{
				Key:        "notes",
				Title:      fmt.Sprintf("Rev %d", v),
				Categories: []frontend.TitleDetailCategory{{Key: "c1", Name: "Cat", Items: []frontend.TitleDetailItem{{Text: "Item"}}}},
			}),
		}, nil
	})
	c.syncRecord(context.Background(), nil, titleDetailRecord("p.one", "One", "1.0.0", "/ether/detail", true, false))

	viewer := &core.Viewer{ID: 1}
	movie := core.Title{Type: core.TypeMovie, Title: "Film", IDs: core.IDs{TMDB: 42}}

	_, _ = c.TitleDetails(viewer, movie)
	wg.Wait()

	// Advance past fresh TTL and update plugin output.
	now = now.Add(titleDetailFreshTTL + time.Minute)
	version.Store(2)

	// Stale open returns Rev 1 immediately and schedules background refresh.
	stale, _ := c.TitleDetails(viewer, movie)
	if len(stale) != 1 || stale[0].Title != "Rev 1" {
		t.Fatalf("stale open = %+v, want Rev 1", stale)
	}
	wg.Wait()

	// Next open serves Rev 2.
	fresh, _ := c.TitleDetails(viewer, movie)
	if len(fresh) != 1 || fresh[0].Title != "Rev 2" {
		t.Fatalf("refreshed open = %+v, want Rev 2", fresh)
	}
}

func TestTitleDetailCacheBoundsConcurrencyAndPluginCount(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	entered := make(chan string, 20)
	release := make(chan struct{})
	var active, peak atomic.Int32
	var seenPlugins sync.Map

	c, wg := newTestTitleDetailCache(&now, func(_ context.Context, pluginID string, req plugins.Request) (plugins.Response, error) {
		seenPlugins.Store(pluginID, true)
		cur := active.Add(1)
		for {
			prev := peak.Load()
			if cur <= prev || peak.CompareAndSwap(prev, cur) {
				break
			}
		}
		entered <- pluginID + ":" + req.Query["tmdbId"]
		<-release
		active.Add(-1)
		return plugins.Response{
			Status: http.StatusOK,
			Body: detailJSON(t, frontend.TitleDetail{
				Key:        pluginID,
				Title:      pluginID,
				Categories: []frontend.TitleDetailCategory{{Key: "c", Name: "Cat", Items: []frontend.TitleDetailItem{{Text: "ok"}}}},
			}),
		}, nil
	})
	c.sem = make(chan struct{}, 2)

	// Register 5 plugins; only the first 3 (by name, then id) may ever be called.
	for i := 1; i <= 5; i++ {
		id := fmt.Sprintf("p.%d", i)
		c.syncRecord(context.Background(), nil, titleDetailRecord(id, fmt.Sprintf("Plugin %d", i), "1.0.0", "/detail", true, false))
	}

	viewer := &core.Viewer{ID: 1}
	// Blast 6 different titles while concurrency cap is 2.
	for id := int64(1); id <= 6; id++ {
		_, _ = c.TitleDetails(viewer, core.Title{Type: core.TypeMovie, Title: "Film", IDs: core.IDs{TMDB: id}})
	}
	<-entered
	<-entered
	close(release)
	wg.Wait()

	if peak.Load() > 2 {
		t.Fatalf("peak concurrent plugin calls = %d, want <= 2", peak.Load())
	}

	// Open one title cleanly with no concurrency contention and verify 3-plugin cap.
	c.sem = make(chan struct{}, 4)
	_, _ = c.TitleDetails(viewer, core.Title{Type: core.TypeMovie, Title: "Check3", IDs: core.IDs{TMDB: 999}})
	wg.Wait()
	if _, called := seenPlugins.Load("p.4"); called {
		t.Fatalf("plugin 4 must never be called beyond 3-plugin bound")
	}
	if _, called := seenPlugins.Load("p.5"); called {
		t.Fatalf("plugin 5 must never be called beyond 3-plugin bound")
	}
	got, _ := c.TitleDetails(viewer, core.Title{Type: core.TypeMovie, Title: "Check3", IDs: core.IDs{TMDB: 999}})
	if len(got) != 3 {
		t.Fatalf("got %d plugin details, want 3", len(got))
	}
}

func TestTitleDetailCacheInvalidatesOnVersionDisableRemoveAndInflightRace(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var mu sync.Mutex
	label := "v1"

	c, wg := newTestTitleDetailCache(&now, func(_ context.Context, _ string, _ plugins.Request) (plugins.Response, error) {
		started <- struct{}{}
		<-release
		mu.Lock()
		cur := label
		mu.Unlock()
		return plugins.Response{
			Status: http.StatusOK,
			Body: detailJSON(t, frontend.TitleDetail{
				Key:        "notes",
				Title:      cur,
				Categories: []frontend.TitleDetailCategory{{Key: "c", Name: "Cat", Items: []frontend.TitleDetailItem{{Text: cur}}}},
			}),
		}, nil
	})
	viewer := &core.Viewer{ID: 1}
	movie := core.Title{Type: core.TypeMovie, Title: "Film", IDs: core.IDs{TMDB: 100}}

	// Start lookup, then disable the plugin while it is in flight.
	c.syncRecord(context.Background(), nil, titleDetailRecord("p.one", "One", "1.0.0", "/detail", true, false))
	_, _ = c.TitleDetails(viewer, movie)
	<-started
	c.syncRecord(context.Background(), nil, titleDetailRecord("p.one", "One", "1.0.0", "/detail", false, false))
	close(release)
	wg.Wait()

	// Re-enable and verify the stale in-flight response was NOT stored.
	release = make(chan struct{})
	c.syncRecord(context.Background(), nil, titleDetailRecord("p.one", "One", "1.0.0", "/detail", true, false))
	if got, _ := c.TitleDetails(viewer, movie); len(got) != 0 {
		t.Fatalf("disabled-mid-flight lookup polluted cache: %+v", got)
	}
	<-started
	close(release)
	wg.Wait()
	if got, _ := c.TitleDetails(viewer, movie); len(got) != 1 || got[0].Title != "v1" {
		t.Fatalf("expected v1 cached, got %+v", got)
	}

	// Updating plugin version clears v1 and fetches v2.
	release = make(chan struct{})
	mu.Lock()
	label = "v2"
	mu.Unlock()
	c.syncRecord(context.Background(), nil, titleDetailRecord("p.one", "One", "2.0.0", "/detail", true, false))
	if got, _ := c.TitleDetails(viewer, movie); len(got) != 0 {
		t.Fatalf("version change should clear previous cached entry, got %+v", got)
	}
	<-started
	close(release)
	wg.Wait()
	if got, _ := c.TitleDetails(viewer, movie); len(got) != 1 || got[0].Title != "v2" {
		t.Fatalf("expected v2 cached, got %+v", got)
	}

	// Uninstalling plugin clears its cached entries immediately.
	c.removePlugin("p.one")
	if got, _ := c.TitleDetails(viewer, movie); len(got) != 0 {
		t.Fatalf("removed plugin still returned cached detail: %+v", got)
	}
}

func TestTitleDetailCacheErrorAndBackoffPaths(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	var mode atomic.Int32 // 0=error, 1=ok, 2=404
	var calls atomic.Int32

	c, wg := newTestTitleDetailCache(&now, func(_ context.Context, _ string, _ plugins.Request) (plugins.Response, error) {
		calls.Add(1)
		switch mode.Load() {
		case 0:
			return plugins.Response{}, errors.New("upstream down")
		case 1:
			return plugins.Response{
				Status: http.StatusOK,
				Body: detailJSON(t, frontend.TitleDetail{
					Key:        "notes",
					Title:      "Good",
					Categories: []frontend.TitleDetailCategory{{Key: "c", Name: "Cat", Items: []frontend.TitleDetailItem{{Text: "ok"}}}},
				}),
			}, nil
		default:
			return plugins.Response{Status: http.StatusNotFound}, nil
		}
	})
	c.syncRecord(context.Background(), nil, titleDetailRecord("p.one", "One", "1.0.0", "/detail", true, false))
	viewer := &core.Viewer{ID: 1}
	movie := core.Title{Type: core.TypeMovie, Title: "Film", IDs: core.IDs{TMDB: 7}}

	// Initial failure caches backoff so immediate re-open does not hammer the plugin.
	_, _ = c.TitleDetails(viewer, movie)
	wg.Wait()
	_, _ = c.TitleDetails(viewer, movie)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("error backoff did not suppress immediate retry: calls=%d", calls.Load())
	}

	// After backoff expires, plugin recovers and populates cache.
	now = now.Add(titleDetailErrorRetry + time.Second)
	mode.Store(1)
	_, _ = c.TitleDetails(viewer, movie)
	wg.Wait()
	if got, _ := c.TitleDetails(viewer, movie); len(got) != 1 || got[0].Title != "Good" {
		t.Fatalf("expected Good after recovery, got %+v", got)
	}

	// When stale refresh fails, preserve last-known-good detail and back off retries.
	now = now.Add(titleDetailFreshTTL + time.Second)
	mode.Store(0)
	if got, _ := c.TitleDetails(viewer, movie); len(got) != 1 || got[0].Title != "Good" {
		t.Fatalf("stale open should return Good, got %+v", got)
	}
	wg.Wait()
	callsAfterStaleErr := calls.Load()
	if got, _ := c.TitleDetails(viewer, movie); len(got) != 1 || got[0].Title != "Good" {
		t.Fatalf("failed stale refresh must keep Good cached, got %+v", got)
	}
	wg.Wait()
	if calls.Load() != callsAfterStaleErr {
		t.Fatalf("failed stale refresh did not back off retries")
	}

	// Explicit 404 after backoff clears stale detail and backs off.
	now = now.Add(titleDetailErrorRetry + time.Second)
	mode.Store(2)
	_, _ = c.TitleDetails(viewer, movie)
	wg.Wait()
	if got, _ := c.TitleDetails(viewer, movie); len(got) != 0 {
		t.Fatalf("404 response should clear stale detail, got %+v", got)
	}
}

func TestTitleDetailCachePendingWithPartialAndEmptyResults(t *testing.T) {
	now := time.Now()
	c, wg := newTestTitleDetailCache(&now, func(context.Context, string, plugins.Request) (plugins.Response, error) {
		return plugins.Response{Status: http.StatusNoContent}, nil
	})
	ctx := context.Background()
	viewer := &core.Viewer{ID: 1}
	movie := core.Title{Type: core.TypeMovie, IDs: core.IDs{TMDB: 550}}
	if details, pending := c.TitleDetails(viewer, movie); len(details) != 0 || pending {
		t.Fatalf("no provider returned %v, pending=%v", details, pending)
	}
	c.syncRecord(ctx, nil, titleDetailRecord("p.one", "One", "1", "/detail", true, false))
	c.syncRecord(ctx, nil, titleDetailRecord("p.two", "Two", "1", "/detail", true, false))
	key := titleDetailCacheKey{pluginID: "p.one", version: "1", route: "/detail", titleKey: titleDetailIdentity(movie)}
	c.entries[key] = titleDetailEntry{hasValue: true, fetched: now, detail: frontend.TitleDetail{Title: "Cached"}}
	for len(c.sem) < cap(c.sem) {
		c.sem <- struct{}{}
	}
	if details, pending := c.TitleDetails(viewer, movie); len(details) != 1 || !pending {
		t.Fatalf("deferred lookup returned %v, pending=%v", details, pending)
	}
	<-c.sem
	if details, pending := c.TitleDetails(viewer, movie); len(details) != 1 || !pending {
		t.Fatalf("scheduled lookup returned %v, pending=%v", details, pending)
	}
	wg.Wait()
	if details, pending := c.TitleDetails(viewer, movie); len(details) != 1 || pending {
		t.Fatalf("settled empty lookup returned %v, pending=%v", details, pending)
	}
}
