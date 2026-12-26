package auditlog

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestStoreSearchFilterAndPages(t *testing.T) {
	ctx := context.Background()
	s := NewStore(store.OpenTest(t))
	base := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return base }
	add := func(i int, category, label, target string) {
		t.Helper()
		if err := s.Add(ctx, Entry{At: base.Add(time.Duration(i) * time.Minute), Category: category, Action: "a", Label: label, Target: target}); err != nil {
			t.Fatal(err)
		}
	}
	add(1, CategoryConsole, "Config › server", "")
	add(2, CategoryPlugin, "Plugin installed", "Seasonal Themes")
	add(3, CategoryConsole, "Collections", "42")
	add(4, "auth", "Sign-in failed", "100%_sure")

	page, err := s.List(ctx, Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) != 4 || page.Entries[0].Label != "Sign-in failed" {
		t.Fatalf("newest first: %+v", page.Entries)
	}
	counts := map[string]int64{}
	for _, c := range page.Categories {
		counts[c.Category] = c.Count
	}
	if counts[CategoryConsole] != 2 || counts[CategoryPlugin] != 1 || counts["auth"] != 1 {
		t.Fatalf("counts: %+v", page.Categories)
	}

	page, _ = s.List(ctx, Query{Categories: []string{CategoryConsole}})
	if len(page.Entries) != 2 {
		t.Fatalf("category filter: %+v", page.Entries)
	}
	page, _ = s.List(ctx, Query{Categories: []string{CategoryConsole, "auth", CategoryConsole}})
	if len(page.Entries) != 3 {
		t.Fatalf("several categories: %+v", page.Entries)
	}
	page, _ = s.List(ctx, Query{Q: "SEASONAL"})
	if len(page.Entries) != 1 || page.Entries[0].Target != "Seasonal Themes" {
		t.Fatalf("search ignores case: %+v", page.Entries)
	}
	// % and _ are matched literally.
	page, _ = s.List(ctx, Query{Q: "0%_"})
	if len(page.Entries) != 1 {
		t.Fatalf("like escaping: %+v", page.Entries)
	}
	page, _ = s.List(ctx, Query{Q: "%"})
	if len(page.Entries) != 1 {
		t.Fatalf("bare %% matches only a literal %%: %+v", page.Entries)
	}

	first, _ := s.List(ctx, Query{Limit: 3})
	if len(first.Entries) != 3 || first.Next == 0 {
		t.Fatalf("first page: %+v", first)
	}
	second, _ := s.List(ctx, Query{Limit: 3, Before: first.Next})
	if len(second.Entries) != 1 || second.Next != 0 || second.Entries[0].Label != "Config › server" {
		t.Fatalf("second page: %+v", second)
	}
}

func TestStoreClipsAndDropsBadDetails(t *testing.T) {
	ctx := context.Background()
	s := NewStore(store.OpenTest(t))
	big := json.RawMessage(`"` + strings.Repeat("x", MaxDetailsBytes) + `"`)
	if err := s.Add(ctx, Entry{Category: "x", Action: "a", Label: strings.Repeat("é", 400), Details: big}); err != nil {
		t.Fatal(err)
	}
	if err := s.Add(ctx, Entry{Category: "x", Action: "a", Label: "bad", Details: json.RawMessage(`{nope`)}); err != nil {
		t.Fatal(err)
	}
	page, _ := s.List(ctx, Query{})
	for _, e := range page.Entries {
		if len(e.Details) != 0 {
			t.Fatalf("details should be dropped: %s", e.Details)
		}
		if len(e.Label) > maxText || !json.Valid([]byte(`"`+e.Label+`"`)) {
			t.Fatalf("label not clipped on a rune: %q", e.Label)
		}
	}
}

func TestStorePrunesByAge(t *testing.T) {
	ctx := context.Background()
	s := NewStore(store.OpenTest(t))
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	_ = s.Add(ctx, Entry{At: now.Add(-DefaultRetention - time.Hour), Category: "x", Action: "a", Label: "old"})
	_ = s.Add(ctx, Entry{At: now, Category: "x", Action: "a", Label: "new"})
	if err := s.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	page, _ := s.List(ctx, Query{})
	if len(page.Entries) != 1 || page.Entries[0].Label != "new" {
		t.Fatalf("prune: %+v", page.Entries)
	}
}

func TestConsoleEntry(t *testing.T) {
	cases := []struct {
		name   string
		req    ConsoleRequest
		ok     bool
		label  string
		target string
	}{
		{"exact route", ConsoleRequest{Method: "PUT", Pattern: "PUT /api/config/{key}", Path: "/api/config/server", Status: 200}, true, "Config", ""},
		{"subtree ids", ConsoleRequest{Method: "POST", Pattern: "/api/plugins/", Path: "/api/plugins/community.october.halloween/settings", Status: 204}, true, "Plugins", ""},
		{"numeric id", ConsoleRequest{Method: "DELETE", Pattern: "/api/collections/", Path: "/api/collections/42", Status: 200}, true, "Collections", ""},
		{"hyphens", ConsoleRequest{Method: "POST", Pattern: "POST /api/plex-servers/{id}/step-aside", Path: "/api/plex-servers/7/step-aside", Status: 200}, true, "Plex servers › step aside", ""},
		{name: "read", req: ConsoleRequest{Method: "GET", Pattern: "GET /api/config/{key}", Path: "/api/config/server", Status: 200}},
		{name: "failed", req: ConsoleRequest{Method: "PUT", Pattern: "PUT /api/config/{key}", Path: "/api/config/server", Status: 422}},
		{name: "preview post", req: ConsoleRequest{Method: "POST", Pattern: "POST /api/rows/preview", Path: "/api/rows/preview", Status: 200}},
		{name: "sign-in plumbing", req: ConsoleRequest{Method: "POST", Pattern: "POST /api/auth/refresh", Path: "/api/auth/refresh", Status: 200}},
		{name: "the log itself", req: ConsoleRequest{Method: "POST", Pattern: "/api/audit-log", Path: "/api/audit-log", Status: 200}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, ok := ConsoleEntry(tc.req)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v (%+v)", ok, tc.ok, e)
			}
			if !ok {
				return
			}
			if e.Label != tc.label || e.Target != tc.target || e.Category != CategoryConsole {
				t.Fatalf("got label %q target %q category %q", e.Label, e.Target, e.Category)
			}
		})
	}
}

func TestEventEntryRedactsAndSkipsNoise(t *testing.T) {
	registry := events.NewBuiltinRegistry()
	payload, _ := json.Marshal(map[string]any{"pluginId": "community.october.halloween", "name": "Seasonal Themes", "version": "2.0.2"})
	e, ok := EventEntry(events.Envelope{Type: events.EventPluginPackageInstalled, OccurredAt: time.Now(), Payload: payload}, registry)
	if !ok || e.Category != "plugin" || e.Target != "Seasonal Themes" || e.Label == events.EventPluginPackageInstalled || len(e.Details) == 0 {
		t.Fatalf("plugin install: ok=%v %+v", ok, e)
	}
	if _, ok := EventEntry(events.Envelope{Type: "viewer.watch.progress"}, registry); ok {
		t.Fatal("watch progress is noise")
	}
	if _, ok := EventEntry(events.Envelope{Type: "playback.stream.seeked"}, registry); ok {
		t.Fatal("stream events are noise")
	}
	if _, ok := EventEntry(events.Envelope{Type: "auth.login.failed", Meta: events.EnvelopeMeta{DryRun: true}}, registry); ok {
		t.Fatal("dry runs stay out")
	}
	e, ok = EventEntry(events.Envelope{Type: "auth.login.failed", Correlation: events.Correlation{ViewerID: 3}}, registry)
	if !ok || e.ActorID != 3 || e.Category != "auth" {
		t.Fatalf("viewer actor: %+v", e)
	}
	// A schema's secret fields are masked before the payload is kept.
	for _, s := range registry.List() {
		for _, f := range s.Fields {
			if !f.Secret {
				continue
			}
			raw, _ := json.Marshal(map[string]any{f.Name: "hunter2"})
			e, ok := EventEntry(events.Envelope{Type: s.Type, Payload: raw}, registry)
			if ok && strings.Contains(string(e.Details), "hunter2") {
				t.Fatalf("%s leaked secret field %s: %s", s.Type, f.Name, e.Details)
			}
			return
		}
	}
}

func TestCollectionRebuildAuditEntry(t *testing.T) {
	registry := events.NewBuiltinRegistry()
	for _, tc := range []struct {
		name    string
		payload string
		label   string
	}{
		{"unchanged", `{"unchanged":true,"added":0,"removed":0}`, ""},
		{"older publisher", `{"added":0,"removed":0}`, ""},
		{"membership changed", `{"collectionName":"Movies / TV","added":4,"removed":2}`, "Movies / TV rebuilt: 4 added, 2 removed"},
		{"removals only", `{"collectionName":"Movies / TV","added":0,"removed":2}`, "Movies / TV rebuilt: 0 added, 2 removed"},
		{"error with no changes", `{"collectionName":"Movies / TV","added":0,"removed":0,"error":"private error"}`, "Movies / TV rebuild failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry, ok := EventEntry(events.Envelope{
				Type: events.EventLibraryCollectionRebuilt, Payload: json.RawMessage(tc.payload),
			}, registry)
			if ok != (tc.label != "") || entry.Label != tc.label {
				t.Fatalf("entry = %+v, kept = %v, want label %q", entry, ok, tc.label)
			}
			if ok && (entry.Target != "Movies / TV" || strings.Contains(string(entry.Details), "private error")) {
				t.Fatalf("unexpected target or details: %+v", entry)
			}
		})
	}
}

func TestRoutineLifecycleAndGuideAuditEntries(t *testing.T) {
	registry := events.NewBuiltinRegistry()
	for _, tc := range []struct {
		name, eventType, payload, category string
	}{
		{"server started", events.EventSystemServerStarted, `{}`, ""},
		{"server crashed", events.EventSystemServerCrashed, `{}`, "system"},
		{"playback started", events.EventPlaybackSessionStarted, `{}`, ""},
		{"playback completed", events.EventPlaybackSessionCompleted, `{}`, ""},
		{"playback stopped", events.EventPlaybackSessionStopped, `{"stopReason":"client_stopped"}`, ""},
		{"failed start stopped", events.EventPlaybackSessionStopped, `{"stopReason":"failed_start"}`, "playback"},
		{"playback failure", events.EventPlaybackSessionFailed, `{}`, "playback"},
		{"playback failover", events.EventPlaybackSourceFailover, `{}`, "playback"},
		{"scheduled guide refreshed", events.EventLiveTVGuideRefreshed, `{"scheduled":true}`, ""},
		{"manual guide refreshed", events.EventLiveTVGuideRefreshed, `{"scheduled":false}`, "livetv"},
		{"older guide refresh", events.EventLiveTVGuideRefreshed, `{}`, "livetv"},
		{"guide failed", events.EventLiveTVGuideFailed, `{}`, "livetv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry, ok := EventEntry(events.Envelope{Type: tc.eventType, Payload: json.RawMessage(tc.payload)}, registry)
			if ok != (tc.category != "") || entry.Category != tc.category {
				t.Fatalf("entry = %+v, kept = %v, want category %q", entry, ok, tc.category)
			}
			if ok && tc.eventType == events.EventPlaybackSessionStopped &&
				(entry.Label != "Playback didn't start" || !strings.Contains(string(entry.Details), `"stopReason":"failed_start"`)) {
				t.Fatalf("failed start label or reason missing: %+v, details %s", entry, entry.Details)
			}
		})
	}
}

func TestWatchStoresBusEvents(t *testing.T) {
	ctx := context.Background()
	s := NewStore(store.OpenTest(t))
	registry := events.NewBuiltinRegistry()
	bus := events.NewBus(events.BusOptions{Registry: registry})
	stop := Watch(bus, registry, s, WatchOptions{ViewerName: func(context.Context, int64) string { return "sam" }})
	defer stop()
	bus.Publish(events.Envelope{Type: "viewer.watch.progress", Correlation: events.Correlation{ViewerID: 2}})
	bus.Publish(events.Envelope{Type: "auth.login.failed", Correlation: events.Correlation{ViewerID: 2}})
	stop()
	s.Close()
	page, err := s.List(ctx, Query{})
	if err != nil || len(page.Entries) != 1 || page.Entries[0].Actor != "sam" || page.Entries[0].Action != "auth.login.failed" {
		t.Fatalf("entries: %+v, error: %v", page.Entries, err)
	}
}

func TestAuditTableOnExistingDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "existing.db")
	db, err := store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a database whose previous release had no audit log.
	if _, err := db.ExecContext(ctx, `DROP TABLE audit_log;
		DELETE FROM schema_migrations WHERE component='auditlog'`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := NewStore(db).Add(ctx, Entry{Category: "console", Action: "PUT config", Label: "Config"}); err != nil {
		t.Fatal(err)
	}
}

func TestFirstCleaningWaitsForTheStartToSettle(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	then := time.Now().Add(-DefaultRetention - time.Hour)
	before := NewStore(db)
	before.now = func() time.Time { return then }
	if err := before.Add(ctx, Entry{At: then, Category: "x", Action: "a", Label: "old"}); err != nil {
		t.Fatal(err)
	}
	entries := func() (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_log`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	settled := make(chan struct{})
	starting := NewStore(db)
	starting.StartSettling(settled)
	starting.Close() // returns once the writer has ended
	if entries() != 1 {
		t.Fatal("the log was cleaned beside the first pages")
	}
	close(settled)
	later := NewStore(db)
	t.Cleanup(later.Close)
	later.StartSettling(settled)
	for entries() != 0 {
		time.Sleep(time.Millisecond)
	}
}
