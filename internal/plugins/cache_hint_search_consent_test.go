package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func installHintVersion(t *testing.T, env *testEnv, version string, caps ...string) Record {
	t.Helper()
	man, _ := json.Marshal(map[string]any{"id": "community.hints.rollback", "version": version, "name": "Hints", "ether": map[string]any{
		"protocol": 1, "kind": "source", "summary": "Cache hints for testing",
		"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
		"capabilities": caps,
	}})
	p, err := env.m.PreviewInstall(context.Background(), Source{Kind: "studio", Manifest: man, Files: map[string][]byte{"dist/plugin.js": []byte("// hints")}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := env.m.Install(context.Background(), p, InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func (f *fakeRuntime) count(path string) int {
	n := 0
	for _, p := range f.paths() {
		if p == path {
			n++
		}
	}
	return n
}

// A search-time ask the adapter claimed while the plugin had
// debrid_cache_hints_search reaches the plugin only if, at dispatch, both
// the current record and the manifest its runtime was opened from still
// declare it: a plugin rolled back to a Play-only version in between
// receives nothing, whether its record changed first (the runtime still
// open from the search version) or its runtime did (a runtime open from
// the Play-only version while the record names the search one).
func TestCacheHintSearchDispatchNeedsConsent(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	const hints = "/ether/debrid/hints"
	play := installHintVersion(t, env, "1.0.0", "debrid_cache_hints")
	search := installHintVersion(t, env, "1.1.0", "debrid_cache_hints_search")
	calls := 0
	ask := func(step string, searchMode, delivered bool) {
		t.Helper()
		_, err := env.m.Call(ctx, search.ID, Request{Method: "POST", Path: hints, Body: json.RawMessage(`{"candidates":[]}`), CacheHintSearch: searchMode, CacheHintPlay: !searchMode})
		if delivered {
			calls++
		}
		if got := env.fake.count(hints); got != calls || (delivered && err != nil) || (!delivered && !errors.Is(err, ErrPermissionDenied)) {
			t.Fatalf("%s: %v, %d calls; want delivered %v", step, err, got, delivered)
		}
	}
	upsert := func(r Record) {
		t.Helper()
		if err := env.m.store.upsert(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	ask("search version", true, true)
	upsert(play)
	ask("record rolled back, runtime from the search version", true, false)
	upsert(search)
	ask("search version again", true, true)
	if _, err := env.m.Rollback(ctx, search.ID); err != nil {
		t.Fatal(err)
	}
	ask("after the rollback", true, false)
	ask("Play ask, a runtime from the Play-only version", false, true)
	upsert(search)
	ask("record names the search version, runtime from the Play-only one", true, false)
	env.m.closeRuntime(search.ID)
	ask("runtime from the search version", true, true)
}

// A Play ask (the search flag unset) reaches the plugin only if both the
// current record and the manifest its runtime was opened from declare
// debrid_cache_hints alone among the two hint capabilities: a manifest that
// declares debrid_cache_hints_search, with or without debrid_cache_hints,
// on either side receives nothing at Play. A Play-only plugin is still asked.
func TestCacheHintPlayDispatchSkipsSearchManifests(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	const hints = "/ether/debrid/hints"
	play := installHintVersion(t, env, "1.0.0", "debrid_cache_hints")
	search := installHintVersion(t, env, "1.1.0", "debrid_cache_hints_search")
	both := installHintVersion(t, env, "1.2.0", "debrid_cache_hints", "debrid_cache_hints_search")
	calls := 0
	ask := func(step string, searchMode, delivered bool) {
		t.Helper()
		_, err := env.m.Call(ctx, play.ID, Request{Method: "POST", Path: hints, Body: json.RawMessage(`{"candidates":[]}`), CacheHintSearch: searchMode, CacheHintPlay: !searchMode})
		if delivered {
			calls++
		}
		if got := env.fake.count(hints); got != calls || (delivered && err != nil) || (!delivered && !errors.Is(err, ErrPermissionDenied)) {
			t.Fatalf("%s: %v, %d calls; want delivered %v", step, err, got, delivered)
		}
	}
	// open makes r the record and opens a fresh runtime from its manifest.
	open := func(r Record) {
		t.Helper()
		if err := env.m.store.upsert(ctx, r); err != nil {
			t.Fatal(err)
		}
		env.m.closeRuntime(r.ID)
	}
	upsert := func(r Record) {
		t.Helper()
		if err := env.m.store.upsert(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	open(both)
	ask("both capabilities", false, false)
	ask("both capabilities, search ask", true, true)
	upsert(play)
	ask("Play-only record, runtime from the version with both", false, false)
	open(search)
	ask("search only", false, false)
	ask("search only, search ask", true, true)
	upsert(play)
	ask("Play-only record, runtime from the search version", false, false)
	open(play)
	ask("Play only", false, true)
	upsert(both)
	ask("record with both, runtime from the Play-only version", false, false)
	upsert(search)
	ask("search record, runtime from the Play-only version", false, false)
	upsert(play)
	ask("Play only again", false, true)
	ask("Play only, search ask", true, false)
}

// A host POST to /ether/debrid/hints that the hints adapter did not mark
// (a manifest-defined setup test, schedule or flow action) is an ordinary
// route call: it reaches a plugin that declares neither hint capability.
func TestCacheHintUnmarkedHintsPostDelivered(t *testing.T) {
	env := newTestEnv(t)
	const hints = "/ether/debrid/hints"
	rec := installHintVersion(t, env, "1.0.0")
	if _, err := env.m.Call(context.Background(), rec.ID, Request{Method: "POST", Path: hints, Body: json.RawMessage(`{"candidates":[]}`)}); err != nil {
		t.Fatal(err)
	}
	if got := env.fake.count(hints); got != 1 {
		t.Fatalf("%d calls; want 1", got)
	}
}

// A search-time ask's X-Ether-Deadline carries milliseconds: an ask that
// starts at .345 s is told start+2 s exactly, not a whole second that falls
// up to a second early. An ordinary route keeps whole seconds.
func TestCacheHintSearchDeadlineHeaderMilliseconds(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	rec := installHintVersion(t, env, "1.1.0", "debrid_cache_hints_search")
	start := time.Date(2026, 11, 29, 12, 0, 0, 345_678_000, time.UTC)
	env.m.now = func() time.Time { return start }
	header := func(path string, search bool) (string, time.Duration) {
		t.Helper()
		if _, err := env.m.Call(ctx, rec.ID, Request{Method: "POST", Path: path, Body: json.RawMessage(`{"candidates":[]}`), CacheHintSearch: search}); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		env.fake.mu.Lock()
		defer env.fake.mu.Unlock()
		last := env.fake.calls[len(env.fake.calls)-1]
		return last.Headers["X-Ether-Deadline"], last.Deadline
	}
	got, deadline := header("/ether/debrid/hints", true)
	if deadline != 2*time.Second {
		t.Fatalf("search ask deadline = %v, want 2s", deadline)
	}
	at, err := time.Parse(time.RFC3339, got)
	if err != nil {
		t.Fatalf("search ask X-Ether-Deadline %q: %v", got, err)
	}
	if want := start.Add(2 * time.Second); at.After(want) || want.Sub(at) > 5*time.Millisecond {
		t.Fatalf("search ask X-Ether-Deadline = %q (%v before start+2s), want within 5 ms of %s", got, want.Sub(at), want.Format(time.RFC3339Nano))
	}
	if got != "2026-11-29T12:00:02.345Z" {
		t.Fatalf("search ask X-Ether-Deadline = %q, want 2026-11-29T12:00:02.345Z", got)
	}
	got, deadline = header("/ether/test", false)
	if want := start.Add(deadline).UTC().Format(time.RFC3339); got != want || strings.Contains(got, ".") {
		t.Fatalf("ordinary route X-Ether-Deadline = %q, want whole seconds %q", got, want)
	}

	// A caller with under 1 ms left: the manager floors the budget at 1 ms
	// (start .345100 + 1 ms = .346100), but the header must not say later
	// than the caller's own deadline (.345800).
	start = time.Date(2020, 1, 2, 12, 0, 0, 345_100_000, time.UTC)
	callerDeadline := time.Date(2020, 1, 2, 12, 0, 0, 345_800_000, time.UTC)
	env.m.now = func() time.Time { return start }
	dctx := deadlineOnlyCtx{Context: ctx, deadline: callerDeadline}
	if _, err := env.m.Call(dctx, rec.ID, Request{Method: "POST", Path: "/ether/debrid/hints", Body: json.RawMessage(`{"candidates":[]}`), CacheHintSearch: true}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("short caller: %v, want deadline exceeded", err)
	}
	env.fake.mu.Lock()
	got = env.fake.calls[len(env.fake.calls)-1].Headers["X-Ether-Deadline"]
	env.fake.mu.Unlock()
	at, err = time.Parse(time.RFC3339, got)
	if err != nil {
		t.Fatalf("short caller X-Ether-Deadline %q: %v", got, err)
	}
	if at.After(callerDeadline) {
		t.Fatalf("short caller X-Ether-Deadline = %q, after the caller's deadline %s", got, callerDeadline.Format(time.RFC3339Nano))
	}
}

// deadlineOnlyCtx reports a deadline without ever being cancelled, so a
// test can hand the manager a caller deadline that is already past by the
// real clock.
type deadlineOnlyCtx struct {
	context.Context
	deadline time.Time
}

func (c deadlineOnlyCtx) Deadline() (time.Time, bool) { return c.deadline, true }
