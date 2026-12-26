package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// An update stops the plugin's running jobs. Work started by a schedule that
// the new version still declares runs again once the update is reconciled;
// one-shot jobs stay stopped.
func TestPluginUpdateStopsJobsAndRequeuesRecurringSchedules(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	env.m.now = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }
	env.m.store.now = env.m.now
	env.m.deps.Now = env.m.now

	manifest := func(version string) []byte {
		return fmt.Appendf(nil, `{"id":"community.example.neutral-sync","version":%q,"name":"Neutral sync",
			"ether":{"protocol":1,"kind":"extension","summary":"Sync fixture",
			"runtime":{"kind":"hosted","entry":"dist/plugin.js"},
			"schedule":[{"every":"15m","call":"/ether/sync","name":"Sync catalogue"}]}}`, version)
	}
	install := func(version string) Record {
		t.Helper()
		p, err := env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: manifest(version), Files: map[string][]byte{"dist/plugin.js": []byte("// sync")}})
		if err != nil {
			t.Fatal(err)
		}
		rec, err := env.m.Install(ctx, p, InstallOptions{AcceptAddedPermissions: true})
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}

	var syncCalls, oneShotCalls atomic.Int32
	stepEntered, oneShotEntered := make(chan struct{}), make(chan struct{})
	markStep, markOneShot := sync.OnceFunc(func() { close(stepEntered) }), sync.OnceFunc(func() { close(oneShotEntered) })
	env.fake.mu.Lock()
	env.fake.routes["/ether/sync"] = func(Request) (Response, error) {
		syncCalls.Add(1)
		return Response{Status: 200, Body: json.RawMessage(`{"job":"import-items"}`)}, nil
	}
	// Both jobs stay running between steps until the update stops them.
	env.fake.routes["/ether/job/import-items"] = func(Request) (Response, error) {
		markStep()
		return Response{Status: 200, Body: json.RawMessage(`{"continueInMs":300000,"progress":"Page 1"}`)}, nil
	}
	env.fake.routes["/ether/job/one-shot"] = func(Request) (Response, error) {
		oneShotCalls.Add(1)
		markOneShot()
		return Response{Status: 200, Body: json.RawMessage(`{"continueInMs":300000,"progress":"Working"}`)}, nil
	}
	env.fake.mu.Unlock()

	rec := install("1.0.0")
	lastHealth := map[string]time.Time{}
	env.m.runOnce(ctx, lastHealth)
	env.m.waitSchedule()
	env.m.mu.Lock()
	scheduled := env.m.scheduleJobs[rec.ID+"|/ether/sync"]
	env.m.mu.Unlock()
	if scheduled == nil {
		t.Fatal("schedule did not start its job")
	}
	oneShot, err := env.m.startResolverJob(rec.ID, json.RawMessage(`{"job":"/ether/job/one-shot"}`), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForPluginJobSignal(t, stepEntered, "scheduled job did not start")
	waitForPluginJobSignal(t, oneShotEntered, "one-shot job did not start")

	install("1.1.0")
	waitForPluginJobSignal(t, scheduled.done, "update did not stop the scheduled job")
	waitForPluginJobSignal(t, oneShot.done, "update did not stop the one-shot job")
	byPath := map[string]ActionJobStatus{}
	for _, job := range fetchPluginJobs(t, env.m, rec.ID) {
		byPath[job.Path] = job
	}
	if job := byPath["/ether/job/import-items"]; job.State != "canceled" || job.Code != pluginUpdateJobCode ||
		!job.ResumesAfterUpdate || job.Error != "" || job.Label != "Sync catalogue" {
		t.Fatalf("stopped scheduled job = %+v", job)
	}
	if job := byPath["/ether/job/one-shot"]; job.State != "canceled" || job.Code != pluginUpdateJobCode ||
		job.ResumesAfterUpdate || job.Error != "" {
		t.Fatalf("stopped one-shot job = %+v", job)
	}

	// The interrupted schedule is due at once; the clock has not moved.
	env.m.runOnce(ctx, lastHealth)
	env.m.waitSchedule()
	if got := syncCalls.Load(); got != 2 {
		t.Fatalf("schedule calls after update = %d, want 2", got)
	}
	if got := oneShotCalls.Load(); got != 1 {
		t.Fatalf("one-shot job ran %d times, want 1", got)
	}
	stopped, running := 0, 0
	for _, job := range fetchPluginJobs(t, env.m, rec.ID) {
		if job.Path != "/ether/job/import-items" {
			continue
		}
		switch {
		case job.Code == pluginUpdateJobCode:
			stopped++
		case job.State == "running":
			running++
		}
	}
	if stopped != 1 || running != 1 {
		t.Fatalf("scheduled job history: stopped=%d running=%d, want the stopped run kept beside the new run", stopped, running)
	}

	// The restarted job is running, so the next pass must not start another.
	env.m.runOnce(ctx, lastHealth)
	env.m.waitSchedule()
	if got := syncCalls.Load(); got != 2 {
		t.Fatalf("schedule overlapped its running job: %d calls", got)
	}
}
