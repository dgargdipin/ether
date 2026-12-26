package plugins

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPluginHealthCallRingOnlyPrunesOverflow(t *testing.T) {
	st := storage{db: store.OpenTest(t), now: time.Now}
	const origin = "plugin ring regression"
	ctx := perftrace.WithOrigin(t.Context(), origin)
	first := CallRecord{Plugin: "plugin.one", Route: "/ether/health", Method: http.MethodGet, Status: http.StatusOK, MS: 10}
	other := CallRecord{Plugin: "plugin.two", Route: "/other", Method: http.MethodGet, Status: http.StatusOK}
	st.addCall(ctx, other)

	census := store.StartCensus()
	defer census.Stop()
	st.addCall(ctx, first)
	census.Stop()
	found := false
	for _, entry := range census.Origins() {
		if entry.Origin == origin {
			found = true
			if entry.Writes != 1 {
				t.Fatalf("a call below the cap should only insert: %+v", entry)
			}
		}
	}
	if !found {
		t.Fatal("call insert was missing from the census")
	}

	latest := first
	latest.MS = 20
	for range CallsCap {
		st.addCall(ctx, latest)
	}
	calls, err := st.calls(ctx, first.Plugin, CallsCap+1)
	if err != nil || len(calls) != CallsCap || calls[len(calls)-1].MS != latest.MS {
		t.Fatalf("overflow did not keep the newest %d calls: %d calls, error %v", CallsCap, len(calls), err)
	}
	calls, err = st.calls(ctx, other.Plugin, CallsCap+1)
	if err != nil || len(calls) != 1 || calls[0].Route != other.Route {
		t.Fatalf("pruning changed another plugin's history: %+v, error %v", calls, err)
	}
}

func TestScheduledHealthKeepsDurableHistoryAndFreshness(t *testing.T) {
	env := newTestEnv(t)
	const origin = "plugin health regression"
	ctx := perftrace.WithOrigin(t.Context(), origin)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	env.m.now = func() time.Time { return now }
	env.m.store.now = env.m.now
	env.m.deps.Now = env.m.now
	rec := env.installHello(t, "1.0.0")
	checkLastOK := func(m *Manager, want time.Time) {
		t.Helper()
		h, err := m.HealthOf(ctx, rec.ID)
		if err != nil || !h.LastOK.Equal(want) {
			t.Fatalf("last good check: %v, want %v, error %v", h.LastOK, want, err)
		}
	}
	lastHealth := make(map[string]time.Time)
	env.fake.routes["/ether/health"] = func(Request) (Response, error) {
		return Response{Status: http.StatusOK, Body: json.RawMessage(`{"status":"attention","reason":"Needs setup"}`)}, nil
	}
	env.m.runOnce(ctx, lastHealth)
	checkLastOK(env.m, time.Time{})
	now = now.Add(time.Minute)
	census := store.StartCensus()
	defer census.Stop()
	env.m.runOnce(ctx, lastHealth)
	census.Stop()
	for _, entry := range census.Origins() {
		if entry.Origin == origin && entry.Writes != 1 {
			t.Fatalf("an unchanged attention result should only record the call: %+v", entry)
		}
	}

	delete(env.fake.routes, "/ether/health")
	now = now.Add(time.Minute)
	env.m.runOnce(ctx, lastHealth)
	firstOK := now
	checkLastOK(env.m, firstOK)

	restarted, err := New(env.m.deps)
	if err != nil {
		t.Fatal(err)
	}
	restarted.RegisterRuntime("hosted", env.fake.open)
	lastHealth = make(map[string]time.Time)
	now = firstOK.Add(healthOKRefresh - time.Minute)
	restarted.runOnce(ctx, lastHealth)
	checkLastOK(restarted, firstOK)
	now = now.Add(time.Minute)
	restarted.runOnce(ctx, lastHealth)
	checkLastOK(env.m, now)

	calls, err := restarted.store.calls(ctx, rec.ID, 5)
	if err != nil || len(calls) != 5 || !calls[0].Created.Equal(now) {
		t.Fatalf("health checks were missing from durable history: %+v, error %v", calls, err)
	}
	for _, call := range calls {
		if call.Route != "/ether/health" || call.Status != http.StatusOK {
			t.Fatalf("unexpected health diagnostic: %+v", call)
		}
	}
}

func TestPluginSchedulerPollsDurableOutboxOncePerPass(t *testing.T) {
	env := newTestEnv(t)
	const origin = "plugin outbox regression"
	ctx := perftrace.WithOrigin(t.Context(), origin)
	rec := env.installHello(t, "1.0.0")
	secondManifest := bytes.ReplaceAll(helloManifest("1.0.0"), []byte(rec.ID), []byte("community.example.second"))
	preview, err := env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: secondManifest, Files: helloFiles()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.m.Install(ctx, preview, InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}

	// Simulate a committed event from another node. The manager receives no
	// in-memory notification for it, so the next pass must read the database.
	if _, err := env.m.store.enqueue(ctx, rec.ID, Event{ID: "external", Name: EventPlaybackStarted}); err != nil {
		t.Fatal(err)
	}
	lastHealth := make(map[string]time.Time)
	env.lead = false
	env.m.runOnce(ctx, lastHealth)
	if events, _, err := env.m.store.outboxBatch(ctx, rec.ID, 50); err != nil || len(events) != 1 {
		t.Fatalf("a follower drained the leader's queue: %+v, error %v", events, err)
	}
	env.lead = true
	env.m.runOnce(ctx, lastHealth)
	if events, _, err := env.m.store.outboxBatch(ctx, rec.ID, 50); err != nil || len(events) != 0 {
		t.Fatalf("the leader left the committed event in the queue: %+v, error %v", events, err)
	}

	census := store.StartCensus()
	defer census.Stop()
	env.m.runOnce(ctx, lastHealth)
	census.Stop()
	var outboxReads int64
	for _, entry := range census.Origins() {
		if entry.Origin != origin {
			continue
		}
		for _, statement := range entry.SQL {
			if strings.Contains(statement.SQL, "plugins_outbox") {
				outboxReads += statement.Count
			}
		}
	}
	if outboxReads != 1 {
		t.Fatalf("empty outbox queries in one pass: %d, want 1", outboxReads)
	}
}
