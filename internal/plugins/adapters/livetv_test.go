package adapters_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
	"github.com/braedonsaunders/ether/internal/store"
)

type livetvTestHarness struct {
	db  *sql.DB
	tv  *livetv.Service
	mgr *plugins.Manager
	reg *extend.Registry
	rt  *listChannelFakeRuntime
	now time.Time
}

func newLiveTVTestHarness(t *testing.T) *livetvTestHarness {
	t.Helper()
	db := store.OpenTest(t)
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)

	tv, err := livetv.New(livetv.Options{
		DB:  db,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tv.Close() })

	reg := extend.New()
	rt := &listChannelFakeRuntime{routes: map[string]func(plugins.Request) (plugins.Response, error){}}

	mgr, err := plugins.New(plugins.Deps{
		DB:       db,
		Registry: reg,
		Tools:    tools.NewCatalogue(),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		IsLeader: func() bool { return true },
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterRuntime("hosted", func(_ plugins.Installed) (plugins.Runtime, error) {
		return rt, nil
	})
	adapters.Attach(mgr, nil, nil, tv)

	return &livetvTestHarness{
		db:  db,
		tv:  tv,
		mgr: mgr,
		reg: reg,
		rt:  rt,
		now: now,
	}
}

func installLiveTVPlugin(t *testing.T, mgr *plugins.Manager) plugins.Record {
	t.Helper()
	man := map[string]any{
		"id":      "community.livetv.fast",
		"version": "1.0.0",
		"name":    "FAST channels",
		"ether": map[string]any{
			"protocol":     1,
			"kind":         "livetv_source",
			"summary":      "Live fast channels for the household",
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": []string{"livetv_channels"},
			"permissions":  map[string]any{"network": []string{"stream.example", "backup.example", "cdn.example"}},
			"contributes": map[string]any{
				"channels": map[string]any{
					"refresh": "6h",
					"test":    true,
				},
			},
		},
	}
	rawMan, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"dist/plugin.js": []byte("// fast channels plugin"),
	}
	preview, err := mgr.PreviewInstall(context.Background(), plugins.Source{
		Kind:     "studio",
		Manifest: rawMan,
		Files:    files,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := mgr.Install(context.Background(), preview, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestLiveTVChannelSourceImportGuideAndLazyStreamOpen(t *testing.T) {
	h := newLiveTVTestHarness(t)
	ctx := context.Background()

	rec := installLiveTVPlugin(t, h.mgr)
	kindID := extend.PluginID(rec.ID, "channels")

	sk, ok := h.tv.KindRegistry().Lookup(kindID)
	if !ok {
		t.Fatalf("expected Live TV SourceKind %s to be registered", kindID)
	}
	sd := sk.Describe()
	if sd.Editor != "plugin" || !sd.YieldsChannels || !sd.YieldsGuide {
		t.Fatalf("unexpected SourceDescribe: %+v", sd)
	}
	desc, ok := h.reg.Get(extend.KindLiveTVSource, kindID)
	if !ok {
		t.Fatalf("expected extend descriptor for %s", kindID)
	}
	meta, err := extend.MetaOf[map[string]any](desc)
	if err != nil {
		t.Fatal(err)
	}
	if meta["yieldsChannels"] != true || meta["yieldsGuide"] != true {
		t.Fatalf("unexpected Live TV descriptor meta: %+v", meta)
	}

	h.rt.routes["/ether/open/unlisted"] = func(plugins.Request) (plugins.Response, error) {
		return plugins.Response{Status: 200, Body: json.RawMessage(`{"url":"https://unlisted.example/backup.m3u8"}`)}, nil
	}

	progStart := h.now.Add(-30 * time.Minute).Format(time.RFC3339)
	progEnd := h.now.Add(30 * time.Minute).Format(time.RFC3339)

	h.rt.routes["/ether/channels.json"] = func(_ plugins.Request) (plugins.Response, error) {
		return plugins.Response{
			Status: 200,
			Body: json.RawMessage(`{
				"channels": [
					{
						"id": "scifi-hd",
						"name": "Sci-Fi 24/7",
						"number": 42,
						"group": "Movies",
						"logo": "https://cdn.example/scifi.png",
						"streams": [
							{"id": "scifi-primary", "name": "Primary CDN"},
							{"openId": "scifi-backup", "name": "Backup Open"}
						]
					}
				]
			}`),
		}, nil
	}
	h.rt.routes["/ether/guide/scifi-hd.json"] = func(req plugins.Request) (plugins.Response, error) {
		if !strings.Contains(req.Path, "from=") || !strings.Contains(req.Path, "to=") {
			t.Fatalf("expected from and to query parameters on guide request, got %s", req.Path)
		}
		payload := map[string]any{
			"programmes": []map[string]any{
				{
					"title":   "Galactic Odyssey",
					"summary": "Deep space exploration.",
					"rating":  "TV-PG",
					"start":   progStart,
					"end":     progEnd,
				},
			},
		}
		raw, _ := json.Marshal(payload)
		return plugins.Response{Status: 200, Body: raw}, nil
	}

	src, err := h.tv.ImportSource(ctx, livetv.Source{
		Name:        "FAST Lineup",
		PlaylistURL: kindID,
	})
	if err != nil {
		t.Fatalf("ImportSource failed: %v", err)
	}
	if src.RefreshHours != 6 {
		t.Fatalf("expected RefreshHours=6 from plugin manifest refresh=6h, got %d", src.RefreshHours)
	}
	if src.ChannelCount != 1 {
		t.Fatalf("expected 1 imported channel, got %d", src.ChannelCount)
	}

	channels, err := h.tv.Channels(ctx)
	if err != nil {
		t.Fatalf("Channels failed: %v", err)
	}
	if len(channels) != 1 {
		t.Fatalf("expected 1 persisted channel, got %d", len(channels))
	}
	ch := channels[0]
	if ch.Name != "Sci-Fi 24/7" || ch.Number != "42" || ch.Group != "Movies" {
		t.Fatalf("unexpected channel metadata: %+v", ch)
	}
	if len(ch.StreamSources) != 2 {
		t.Fatalf("expected 2 stream sources, got %+v", ch.StreamSources)
	}
	if ch.StreamSources[0].URL != "plugin://"+rec.ID+"/stream/tv/scifi-primary" {
		t.Fatalf("unexpected primary stream URL: %s", ch.StreamSources[0].URL)
	}
	if ch.StreamSources[1].URL != "plugin://"+rec.ID+"/open/scifi-backup" {
		t.Fatalf("unexpected backup stream URL: %s", ch.StreamSources[1].URL)
	}
	if ch.StreamSources[0].AuthSourceID != src.ID || ch.StreamSources[1].AuthSourceID != src.ID {
		t.Fatalf("expected all plugin stream sources to carry AuthSourceID=%q, got %+v", src.ID, ch.StreamSources)
	}

	// Verify EPG guide programmes were imported and matched to the channel.
	owner := &core.User{ID: 1, IsOwner: true}
	progs, err := h.tv.Guide(ctx, owner, h.now.Add(-time.Hour), h.now.Add(time.Hour))
	if err != nil {
		t.Fatalf("Guide failed: %v", err)
	}
	if len(progs) != 1 || progs[0].ChannelID != ch.ID || progs[0].Item.Title != "Galactic Odyssey" {
		t.Fatalf("expected imported EPG programme on channel %s, got %+v", ch.ID, progs)
	}

	// Lazy tune-time stream resolution via /stream/tv/{id}.json and /ether/open/{id}.
	h.rt.routes["/stream/tv/scifi-primary.json"] = func(_ plugins.Request) (plugins.Response, error) {
		return plugins.Response{
			Status: 200,
			Body: json.RawMessage(`{
				"streams": [
					{
						"url": "https://stream.example/scifi/master.m3u8",
						"behaviorHints": {
							"proxyHeaders": {
								"request": {"X-Auth-Token": "tok-123"}
							}
						}
					}
				]
			}`),
		}, nil
	}
	h.rt.routes["/ether/open/scifi-backup"] = func(_ plugins.Request) (plugins.Response, error) {
		return plugins.Response{
			Status: 200,
			Body: json.RawMessage(`{
				"url": "https://backup.example/scifi/index.m3u8",
				"headers": {"Referer": "https://fast.example/"}
			}`),
		}, nil
	}

	u1, hdr1, err := h.tv.ResolveStreamSource(ctx, ch, ch.StreamSources[0])
	if err != nil {
		t.Fatalf("ResolveStreamSource primary failed: %v", err)
	}
	if u1 != "https://stream.example/scifi/master.m3u8" || hdr1.Get("X-Auth-Token") != "tok-123" {
		t.Fatalf("unexpected resolved primary stream: url=%q hdr=%v", u1, hdr1)
	}

	u2, hdr2, err := h.tv.ResolveStreamSource(ctx, ch, ch.StreamSources[1])
	if err != nil {
		t.Fatalf("ResolveStreamSource backup failed: %v", err)
	}
	if u2 != "https://backup.example/scifi/index.m3u8" || hdr2.Get("Referer") != "https://fast.example/" {
		t.Fatalf("unexpected resolved backup stream: url=%q hdr=%v", u2, hdr2)
	}

	direct := ch.StreamSources[0]
	direct.URL = "https://stream.example/scifi/master.m3u8"
	if raw, _, err := h.tv.ResolveStreamSource(ctx, ch, direct); err != nil || raw != direct.URL {
		t.Fatalf("declared direct stream: %q, %v", raw, err)
	}
	direct.URL = "https://unlisted.example/scifi/master.m3u8"
	if _, _, err := h.tv.ResolveStreamSource(ctx, ch, direct); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("unlisted direct stream: %v", err)
	}
	lazy := ch.StreamSources[1]
	lazy.URL = "plugin://" + rec.ID + "/ether/open/unlisted"
	if _, _, err := h.tv.ResolveStreamSource(ctx, ch, lazy); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("unlisted resolved stream: %v", err)
	}

	// Disabling unregisters the Live TV source kind; re-enabling restores it; removing deletes it.
	if err := h.mgr.SetEnabled(ctx, rec.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.tv.KindRegistry().Lookup(kindID); ok {
		t.Fatal("expected Live TV SourceKind to be unregistered on disable")
	}
	if err := h.mgr.SetEnabled(ctx, rec.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.tv.KindRegistry().Lookup(kindID); !ok {
		t.Fatal("expected Live TV SourceKind to be re-registered on enable")
	}
	if err := h.mgr.Remove(ctx, rec.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.tv.KindRegistry().Lookup(kindID); ok {
		t.Fatal("expected Live TV SourceKind to be unregistered on remove")
	}
}

func TestLiveTVHealthFailureOnOpenAndFetch(t *testing.T) {
	h := newLiveTVTestHarness(t)
	ctx := context.Background()

	rec := installLiveTVPlugin(t, h.mgr)
	kindID := extend.PluginID(rec.ID, "channels")

	h.rt.routes["/ether/channels.json"] = func(_ plugins.Request) (plugins.Response, error) {
		return plugins.Response{Status: 502, Body: json.RawMessage(`{"error":"bad gateway"}`)}, nil
	}
	if _, err := h.tv.ImportSource(ctx, livetv.Source{Name: "Broken", PlaylistURL: kindID}); err == nil {
		t.Fatal("expected ImportSource error when /ether/channels.json returns HTTP 502")
	}

	health, err := h.mgr.HealthOf(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(health.Failures) != 1 || health.Status != "error" {
		t.Fatalf("expected 1 recorded health failure after 502, got %+v", health)
	}

	// Stream open failure also records a plugin health failure and returns core.ErrNotAvailable.
	h.rt.routes["/ether/open/broken-stream"] = func(_ plugins.Request) (plugins.Response, error) {
		return plugins.Response{Status: 500, Body: json.RawMessage(`{"error":"failed"}`)}, nil
	}
	_, _, err = h.tv.ResolveStreamSource(ctx, livetv.Channel{ID: "ch1"}, livetv.StreamSource{
		ID:  "s1",
		URL: "plugin://" + rec.ID + "/ether/open/broken-stream",
	})
	if !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("expected ErrNotAvailable on failed plugin stream open, got %v", err)
	}
	health, err = h.mgr.HealthOf(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(health.Failures) != 2 {
		t.Fatalf("expected 2 recorded health failures, got %+v", health)
	}
}

func TestLiveTVHostedRefreshGetsGrantedLimitsWhileViewerAndHealthKeepRouteCaps(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)

	tv, err := livetv.New(livetv.Options{
		DB:  db,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tv.Close() })

	eng := wasm.NewEngine(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = eng.Close() })

	mgr, err := plugins.New(plugins.Deps{
		DB:       db,
		Registry: extend.New(),
		Tools:    tools.NewCatalogue(),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		IsLeader: func() bool { return true },
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterRuntime("hosted", plugins.HostedRuntimeFactory(eng))
	adapters.Attach(mgr, nil, nil, tv)

	var (
		mu       sync.Mutex
		observed = map[string]struct {
			Deadline       string `json:"deadline"`
			UnitBudget     int64  `json:"unitBudget"`
			HeaderDeadline string `json:"headerDeadline"`
		}{}
	)
	recordFromLogs := func(ctx context.Context, pluginID string) {
		for _, key := range []string{"channels", "guide", "stream", "open", "health"} {
			raw, ok, err := mgr.HostFor(pluginID).KVGet(ctx, "lim:"+key)
			if err != nil || !ok {
				continue
			}
			var v struct {
				Deadline       string `json:"deadline"`
				UnitBudget     int64  `json:"unitBudget"`
				HeaderDeadline string `json:"headerDeadline"`
			}
			if json.Unmarshal(raw, &v) == nil {
				mu.Lock()
				observed[key] = v
				mu.Unlock()
			}
		}
	}

	progStart := now.Add(-30 * time.Minute).Format(time.RFC3339)
	progEnd := now.Add(30 * time.Minute).Format(time.RFC3339)

	man := map[string]any{
		"id":      "community.livetv.sports",
		"version": "1.0.0",
		"name":    "Sports Live TV",
		"ether": map[string]any{
			"protocol": 1,
			"kind":     "livetv_source",
			"summary":  "Live sports channels and event guide",
			"runtime": map[string]any{
				"kind":  "hosted",
				"entry": "dist/plugin.js",
				"limits": map[string]any{
					"deadline":   "2h",
					"unitBudget": int64(5000000),
				},
			},
			"capabilities": []string{"livetv_channels"},
			"permissions":  map[string]any{"network": []string{"stream.example", "backup.example", "cdn.example"}},
			"contributes": map[string]any{
				"channels": map[string]any{
					"refresh": "2h",
					"test":    true,
				},
			},
		},
	}
	rawMan, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	js := `
globalThis.handle = function(req) {
  const lim = ether.runtime.limits();
  const snap = JSON.stringify({
    deadline: lim.deadline,
    unitBudget: lim.unitBudget,
    headerDeadline: (req.headers && req.headers["X-Ether-Deadline"]) || "",
  });
  const p = req.path || "";
  if (p === "/ether/channels.json") {
    ether.kv.put("lim:channels", snap);
    return {
      status: 200,
      body: {
        channels: [{
          id: "sports-main",
          name: "Sports Main",
          number: 101,
          streams: [
            { id: "sports-stream", name: "Main Feed" },
            { openId: "sports-open", name: "Backup Feed" }
          ]
        }]
      }
    };
  }
  if (p.indexOf("/ether/guide/sports-main.json") === 0) {
    ether.kv.put("lim:guide", snap);
    return {
      status: 200,
      body: {
        programmes: [{
          title: "Championship Live",
          start: "` + progStart + `",
          end: "` + progEnd + `"
        }]
      }
    };
  }
  if (p === "/stream/tv/sports-stream.json") {
    ether.kv.put("lim:stream", snap);
    return { status: 200, body: { streams: [{ url: "https://cdn.example/live.m3u8" }] } };
  }
  if (p === "/ether/open/sports-open") {
    ether.kv.put("lim:open", snap);
    return { status: 200, body: { url: "https://cdn.example/backup.m3u8" } };
  }
  if (p === "/ether/health") {
    ether.kv.put("lim:health", snap);
    return { status: 200, body: { status: "ok" } };
  }
  return { status: 404, body: {} };
};
`
	ctx := context.Background()
	prev, err := mgr.PreviewInstall(ctx, plugins.Source{
		Kind:     "studio",
		Manifest: rawMan,
		Files:    map[string][]byte{"dist/plugin.js": []byte(js)},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := mgr.Install(ctx, prev, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}

	kindID := extend.PluginID(rec.ID, "channels")
	if _, err := tv.ImportSource(ctx, livetv.Source{Name: "Sports", PlaylistURL: kindID}); err != nil {
		t.Fatalf("ImportSource: %v", err)
	}
	channels, err := tv.Channels(ctx)
	if err != nil || len(channels) != 1 {
		t.Fatalf("Channels: %v (%d)", err, len(channels))
	}
	ch := channels[0]
	for i, ss := range ch.StreamSources {
		if _, _, err := tv.ResolveStreamSource(ctx, ch, ss); err != nil {
			t.Fatalf("ResolveStreamSource[%d]: %v", i, err)
		}
	}
	if _, err := mgr.CheckHealth(ctx, rec.ID); err != nil {
		t.Fatalf("CheckHealth: %v", err)
	}

	recordFromLogs(ctx, rec.ID)

	for _, tc := range []struct {
		key      string
		deadline string
		units    int64
		wantHdr  time.Time
	}{
		{"channels", "2h0m0s", 5000000, now.Add(2 * time.Hour)},
		{"guide", "2h0m0s", 5000000, now.Add(2 * time.Hour)},
		{"stream", "10s", 100000, now.Add(10 * time.Second)},
		{"open", "3s", 30000, now.Add(3 * time.Second)},
		{"health", "5s", 5000000, now.Add(5 * time.Second)},
	} {
		got, ok := observed[tc.key]
		if !ok {
			t.Fatalf("missing observed limits for %s", tc.key)
		}
		if got.Deadline != tc.deadline || got.UnitBudget != tc.units {
			t.Fatalf("%s: got deadline=%q unitBudget=%d, want %q / %d", tc.key, got.Deadline, got.UnitBudget, tc.deadline, tc.units)
		}
		if got.HeaderDeadline != tc.wantHdr.UTC().Format(time.RFC3339) {
			t.Fatalf("%s: got X-Ether-Deadline=%q, want %q", tc.key, got.HeaderDeadline, tc.wantHdr.UTC().Format(time.RFC3339))
		}
	}
}
