package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/core"
)

type beatSyncCluster struct {
	*fakeMembers
	syncCalls int
	syncErr   error
}

func (b *beatSyncCluster) BeatSync(context.Context) error {
	b.syncCalls++
	return b.syncErr
}

// setupDrainTestApp uses the real playback manager with an isolated node
// fixture. Startup workers keep the original app's cluster runtime.
func setupDrainTestApp(t *testing.T) *App {
	t.Helper()
	running := setupTestApp(t, true)
	return &App{
		cfg:      running.cfg,
		playback: running.playback,
		cluster:  &fakeMembers{Solo: running.cluster.(*cluster.Solo)},
	}
}

func TestDrainOwnerInterlock(t *testing.T) {
	a := setupDrainTestApp(t)
	cu := &clusterUpdates{a: a}

	if a.nodeDraining() || a.activeDrainOwners() != 0 {
		t.Fatalf("initial drain state = %v owners = %v", a.nodeDraining(), a.activeDrainOwners())
	}

	// Updater and manual drain bits coexist independently.
	cu.SetDraining(true)
	if !a.nodeDraining() || !a.playback.Draining() {
		t.Fatal("updater drain did not activate node and playback draining")
	}
	if !a.hasOtherDrainOwner(drainOwnerManual) {
		t.Fatal("expected updater bit to register as another owner relative to manual")
	}
	if a.hasOtherDrainOwner(drainOwnerUpdater) {
		t.Fatal("unexpected other owner when only updater is active")
	}

	if got := a.setDrainOwner(drainOwnerManual, true); !got {
		t.Fatal("expected draining=true with manual+updater")
	}
	a.applyDrainState("manual")
	if a.activeDrainOwners() != drainOwnerUpdater|drainOwnerManual {
		t.Fatalf("owners = %v, want updater|manual", a.activeDrainOwners())
	}

	// Updater releasing its bit must NOT clear manual drain.
	cu.SetDraining(false)
	if !a.nodeDraining() || !a.playback.Draining() {
		t.Fatal("clearing updater drain clobbered active manual drain")
	}
	if a.activeDrainOwners() != drainOwnerManual {
		t.Fatalf("owners after updater clear = %v, want manual", a.activeDrainOwners())
	}

	// CLI and shutdown owners also keep node draining across updater clear.
	a.setDrainOwner(drainOwnerCLI, true)
	a.setDrainOwner(drainOwnerManual, false)
	a.applyDrainState("manual")
	if !a.nodeDraining() || !a.playback.Draining() {
		t.Fatal("clearing manual drain clobbered active CLI drain")
	}

	a.setDrainOwner(drainOwnerShutdown, true)
	a.setDrainOwner(drainOwnerCLI, false)
	a.applyDrainState("cli")
	if !a.nodeDraining() || !a.playback.Draining() {
		t.Fatal("clearing CLI drain clobbered active shutdown drain")
	}

	// Releasing the last owner returns node and playback to rotation.
	if got := a.setDrainOwner(drainOwnerShutdown, false); got {
		t.Fatal("expected draining=false after last owner released")
	}
	a.applyDrainState("shutdown")
	if a.nodeDraining() || a.playback.Draining() || a.activeDrainOwners() != 0 {
		t.Fatalf("expected clean undrained state: node=%v playback=%v owners=%v",
			a.nodeDraining(), a.playback.Draining(), a.activeDrainOwners())
	}
}

func TestClusterManageHandlerRefusesUndrainWhenOtherOwnerActive(t *testing.T) {
	cases := []struct {
		name  string
		owner drainOwner
	}{
		{name: "cli", owner: drainOwnerCLI},
		{name: "shutdown", owner: drainOwnerShutdown},
		{name: "updater", owner: drainOwnerUpdater},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := setupDrainTestApp(t)
			a.setDrainOwner(tc.owner, true)
			a.applyDrainState(tc.name)

			// Manual undrain must be rejected with 409 Conflict and preserve drain.
			w := httptest.NewRecorder()
			a.clusterManageHandler().ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/node", strings.NewReader(`{"draining":false}`)))
			if w.Code != http.StatusConflict {
				t.Fatalf("undrain status = %d, want 409: %s", w.Code, w.Body.String())
			}
			if !a.nodeDraining() || !a.playback.Draining() {
				t.Fatal("rejected undrain must leave node and playback draining")
			}

			// Manual drain=true may still be added without clobbering the other owner.
			w = httptest.NewRecorder()
			a.clusterManageHandler().ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/node", strings.NewReader(`{"draining":true}`)))
			if w.Code != http.StatusOK {
				t.Fatalf("manual drain=true status = %d, want 200: %s", w.Code, w.Body.String())
			}
			if a.activeDrainOwners() != tc.owner|drainOwnerManual {
				t.Fatalf("owners = %v, want %v", a.activeDrainOwners(), tc.owner|drainOwnerManual)
			}

			// Once the non-manual owner releases, manual undrain succeeds.
			a.setDrainOwner(tc.owner, false)
			a.applyDrainState(tc.name)
			w = httptest.NewRecorder()
			a.clusterManageHandler().ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/node", strings.NewReader(`{"draining":false}`)))
			if w.Code != http.StatusOK {
				t.Fatalf("undrain after other owner released status = %d, want 200: %s", w.Code, w.Body.String())
			}
			if a.nodeDraining() || a.playback.Draining() {
				t.Fatal("expected node and playback undrained after manual release")
			}
		})
	}
}

func TestClusterUpgradeSummary(t *testing.T) {
	t.Run("uniform versions", func(t *testing.T) {
		nodes := []cluster.Node{
			{ID: "n1", Name: "alpha", Version: "0.4.2", Live: true},
			{ID: "n2", Name: "beta", Version: "0.4.2", Live: true},
		}
		got := ClusterUpgradeSummary(nodes, nil, false)
		if got.LatestVersion != "0.4.2" || got.Skewed || got.SchemaAhead || got.Lease != nil {
			t.Fatalf("unexpected summary: %+v", got)
		}
		if len(got.BehindNodes) != 0 {
			t.Fatalf("BehindNodes = %v, want empty", got.BehindNodes)
		}
		wantVersions := map[string][]string{"0.4.2": {"alpha", "beta"}}
		if !reflect.DeepEqual(got.Versions, wantVersions) {
			t.Fatalf("Versions = %v, want %v", got.Versions, wantVersions)
		}
	})

	t.Run("mixed versions and offline nodes ignored", func(t *testing.T) {
		nodes := []cluster.Node{
			{ID: "n1", Name: "alpha", Version: "0.4.1", Live: true},
			{ID: "n2", Name: "beta", Version: "0.4.2", Live: true},
			{ID: "n3", Name: "gamma", Version: "0.4.0", Live: true},
			{ID: "n4", Name: "offline-old", Version: "0.3.0", Live: false},
			{ID: "n5", Name: "offline-new", Version: "0.9.0", Live: false},
		}
		got := ClusterUpgradeSummary(nodes, nil, false)
		if got.LatestVersion != "0.4.2" || !got.Skewed {
			t.Fatalf("unexpected latest/skew: %+v", got)
		}
		wantBehind := []string{"alpha", "gamma"}
		if !reflect.DeepEqual(got.BehindNodes, wantBehind) {
			t.Fatalf("BehindNodes = %v, want %v", got.BehindNodes, wantBehind)
		}
		wantVersions := map[string][]string{
			"0.4.0": {"gamma"},
			"0.4.1": {"alpha"},
			"0.4.2": {"beta"},
		}
		if !reflect.DeepEqual(got.Versions, wantVersions) {
			t.Fatalf("Versions = %v, want %v", got.Versions, wantVersions)
		}
	})

	t.Run("offline stale node does not trigger skew", func(t *testing.T) {
		nodes := []cluster.Node{
			{ID: "n1", Name: "alpha", Version: "0.4.2", Live: true},
			{ID: "n2", Name: "offline", Version: "0.4.0", Live: false},
		}
		got := ClusterUpgradeSummary(nodes, nil, false)
		if got.Skewed || got.LatestVersion != "0.4.2" || len(got.BehindNodes) != 0 {
			t.Fatalf("offline node caused skew: %+v", got)
		}
	})

	t.Run("active lease holder and schema ahead", func(t *testing.T) {
		acq := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
		exp := acq.Add(20 * time.Minute)
		nodes := []cluster.Node{
			{ID: "n1", Name: "alpha", Version: "0.4.1", Live: true},
			{ID: "n2", Name: "beta", Version: "0.4.2", Live: true},
		}
		lease := &cluster.LeaseHolder{
			NodeID:     "n1",
			Version:    "0.4.2",
			AcquiredAt: acq,
			ExpiresAt:  exp,
		}
		got := ClusterUpgradeSummary(nodes, lease, true)
		if !got.SchemaAhead {
			t.Fatal("expected SchemaAhead=true")
		}
		if got.Lease == nil || got.Lease.NodeID != "n1" || got.Lease.NodeName != "alpha" ||
			got.Lease.Version != "0.4.2" || !got.Lease.AcquiredAt.Equal(acq) || !got.Lease.ExpiresAt.Equal(exp) {
			t.Fatalf("unexpected Lease: %+v", got.Lease)
		}
	})
}

func TestClusterUpdatesPropagateDrainUsesBeatSync(t *testing.T) {
	bc := &beatSyncCluster{}
	cu := &clusterUpdates{a: &App{cluster: bc}}

	if err := cu.PropagateDrain(context.Background()); err != nil {
		t.Fatalf("PropagateDrain: %v", err)
	}
	if bc.syncCalls != 1 {
		t.Fatalf("BeatSync calls = %d, want 1", bc.syncCalls)
	}

	wantErr := errors.New("sync failed")
	bc.syncErr = wantErr
	if err := cu.PropagateDrain(context.Background()); !errors.Is(err, wantErr) {
		t.Fatalf("PropagateDrain err = %v, want %v", err, wantErr)
	}
}

func TestWithStartupMigrationLockStandalonePassthrough(t *testing.T) {
	a := setupTestApp(t, true)
	called := false
	if err := a.withStartupMigrationLock(context.Background(), func() error {
		called = true
		return nil
	}); err != nil {
		t.Fatalf("withStartupMigrationLock: %v", err)
	}
	if !called {
		t.Fatal("expected fn to run on standalone/SQLite app")
	}

	want := errors.New("migration boom")
	if err := a.withStartupMigrationLock(context.Background(), func() error {
		return want
	}); !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

func TestActiveSessionCountBrokerDeduplicatesAndFiltersInactive(t *testing.T) {
	p := &activityPlayback{entries: map[string]*core.PlaySession{
		"s1": {ID: "s1", Liveness: core.SessionLivenessPlaying, UserID: 1, Key: 10},
		"s2": {ID: "s2", Liveness: core.SessionLivenessPaused, ViewerState: "paused", UserID: 2, Key: 11},
		"s3": {ID: "s3", Liveness: core.SessionLivenessStopped, ViewerState: "stopped", UserID: 3, Key: 12},
	}}
	a := &App{brokerPlayback: p}
	if got := a.activeSessionCount(); got != 1 {
		t.Fatalf("activeSessionCount = %d, want 1", got)
	}
}

func TestClusterManageHandlerRefusesUndrainWhenRawDrainActive(t *testing.T) {
	a := setupDrainTestApp(t)
	// Simulate private_drain.go setting a.draining directly without a typed owner bit.
	a.draining.Store(true)
	a.playback.SetDraining(true)

	if !a.hasOtherDrainOwner(drainOwnerManual) {
		t.Fatal("expected raw draining flag to register as another active drain owner")
	}
	if got := a.setDrainOwner(drainOwnerManual, false); !got {
		t.Fatal("clearing unset manual bit must not clear raw draining flag")
	}

	w := httptest.NewRecorder()
	a.clusterManageHandler().ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/node", strings.NewReader(`{"draining":false}`)))
	if w.Code != http.StatusConflict {
		t.Fatalf("undrain with raw draining active status = %d, want 409: %s", w.Code, w.Body.String())
	}
	if !a.nodeDraining() {
		t.Fatal("rejected undrain must preserve raw draining flag")
	}
}
