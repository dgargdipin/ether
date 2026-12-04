package adapters_test

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

func installHintPluginWith(t *testing.T, h *listTestHarness, id string, caps ...string) plugins.Record {
	t.Helper()
	man := map[string]any{"id": id, "version": "1.0.0", "name": "Test cache hints", "ether": map[string]any{
		"protocol": 1, "kind": "source", "summary": "Cache hints for testing",
		"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
		"capabilities": caps,
	}}
	raw, _ := json.Marshal(man)
	p, err := h.mgr.PreviewInstall(t.Context(), plugins.Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte("// fixture")}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := h.mgr.Install(t.Context(), p, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

type hintRequests struct {
	mu   sync.Mutex
	reqs map[string]plugins.Request
}

func (r *hintRequests) route(_ context.Context, req plugins.Request) (plugins.Response, error) {
	if req.Path != "/ether/debrid/hints" {
		return plugins.Response{Status: 404}, nil
	}
	r.mu.Lock()
	r.reqs[req.PluginID] = req
	r.mu.Unlock()
	return plugins.Response{Status: 200, Body: json.RawMessage(`{"cached":{}}`)}, nil
}

func (r *hintRequests) take() map[string]plugins.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.reqs
	r.reqs = map[string]plugins.Request{}
	return out
}

func sortedIDs(m map[string]plugins.Request) []string {
	var ids []string
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// Consent: Play asks only plugins with debrid_cache_hints and not
// debrid_cache_hints_search, search-time asks only plugins with
// debrid_cache_hints_search, which is valid on its own. A search-time ask
// is the same route and body, marked as the search mode, and the plugin
// gets Ether's remaining budget (up to 2 s) as its deadline instead of
// Play's 500 ms.
func TestDebridCacheHintsSearchConsentAndWire(t *testing.T) {
	h := newListTestHarness(t)
	hints := adapters.AttachDebridCacheHints(h.mgr, debrid.NewService(config.Debrid{}, debrid.Options{}))
	installHintPluginWith(t, h, "community.hints.search", "debrid_cache_hints_search")
	if hints.Enabled() || !hints.SearchReady("movie:1") {
		t.Fatalf("with only a search plugin: Play enabled %v, search ready %v", hints.Enabled(), hints.SearchReady("movie:1"))
	}
	installHintPluginWith(t, h, "community.hints.play", "debrid_cache_hints")
	installHintPluginWith(t, h, "community.hints.both", "debrid_cache_hints", "debrid_cache_hints_search")
	reqs := &hintRequests{reqs: map[string]plugins.Request{}}
	h.rt.callContext = reqs.route

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	hints.CacheHints(ctx, hintCands, func(map[string][]string) {})
	cancel()
	play := reqs.take()
	if ids := sortedIDs(play); !slices.Equal(ids, []string{"community.hints.play"}) {
		t.Fatalf("Play asked %v", ids)
	}
	for id, req := range play {
		if req.CacheHintSearch || req.Deadline > 500*time.Millisecond {
			t.Fatalf("%s: Play request search=%v deadline=%v, want at most 500 ms", id, req.CacheHintSearch, req.Deadline)
		}
	}

	ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	hints.SearchCacheHints(ctx, "movie:1", hintCands, func(map[string][]string) {})
	search := reqs.take()
	if ids := sortedIDs(search); !slices.Equal(ids, []string{"community.hints.both", "community.hints.search"}) {
		t.Fatalf("search asked %v", ids)
	}
	for id, req := range search {
		if !req.CacheHintSearch || req.Deadline <= 1500*time.Millisecond || req.Deadline > 2*time.Second {
			t.Fatalf("%s: search request search=%v deadline=%v, want the remaining budget", id, req.CacheHintSearch, req.Deadline)
		}
		if string(req.Body) != string(play["community.hints.play"].Body) || req.Method != "POST" {
			t.Fatalf("%s: search body %s, want the Play body %s", id, req.Body, play["community.hints.play"].Body)
		}
		dl, err := time.Parse(time.RFC3339, req.Headers["X-Ether-Deadline"])
		if err != nil || time.Until(dl) > 2*time.Second || time.Until(dl) < -time.Second {
			t.Fatalf("%s: advertised deadline %q", id, req.Headers["X-Ether-Deadline"])
		}
	}
}

// The search mode never outlasts the caller: a shorter context is the
// deadline the plugin gets.
func TestDebridCacheHintsSearchDeadlineFollowsCaller(t *testing.T) {
	h := newListTestHarness(t)
	hints := adapters.AttachDebridCacheHints(h.mgr, debrid.NewService(config.Debrid{}, debrid.Options{}))
	installHintPluginWith(t, h, "community.hints.search", "debrid_cache_hints_search")
	reqs := &hintRequests{reqs: map[string]plugins.Request{}}
	h.rt.callContext = reqs.route
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	hints.SearchCacheHints(ctx, "movie:1", hintCands, func(map[string][]string) {})
	req, ok := reqs.take()["community.hints.search"]
	if !ok || req.Deadline > 300*time.Millisecond || req.Deadline <= 0 {
		t.Fatalf("asked %v with deadline %v, want at most the caller's 300 ms", ok, req.Deadline)
	}
}

// A search-time ask that times out says nothing about the plugin's health.
func TestDebridCacheHintsSearchTimeoutKeepsPluginHealthy(t *testing.T) {
	h := newListTestHarness(t)
	rec := installHintPluginWith(t, h, "community.hints.search", "debrid_cache_hints_search")
	hints := adapters.AttachDebridCacheHints(h.mgr, debrid.NewService(config.Debrid{}, debrid.Options{}))
	h.rt.callContext = func(ctx context.Context, req plugins.Request) (plugins.Response, error) {
		<-ctx.Done()
		return plugins.Response{}, ctx.Err()
	}
	before, err := h.mgr.HealthOf(t.Context(), rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	hints.SearchCacheHints(ctx, "movie:1", hintCands, func(m map[string][]string) { t.Errorf("handed on %v", m) })
	after, err := h.mgr.HealthOf(t.Context(), rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != before.Status || after.Slow != before.Slow || len(after.Failures) != len(before.Failures) || after.LastError != before.LastError {
		t.Fatalf("health changed: before %+v after %+v", before, after)
	}
}
