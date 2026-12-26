package updater

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

type propagatingCoord struct {
	*fakeCoord
	propMu    sync.Mutex
	propCalls int
	propErr   error
}

func (c *propagatingCoord) PropagateDrain(context.Context) error {
	c.propMu.Lock()
	c.propCalls++
	err := c.propErr
	c.propMu.Unlock()
	return err
}

func (c *propagatingCoord) propagateCount() int {
	c.propMu.Lock()
	defer c.propMu.Unlock()
	return c.propCalls
}

func TestDrainPropagationGraceAtZeroSessions(t *testing.T) {
	lease := &fakeLease{ttl: 20 * time.Minute}
	var pc *propagatingCoord
	h := newHarness(t, func(o *ManagerOptions) {
		fc := &fakeCoord{lease: lease, node: "a"}
		pc = &propagatingCoord{fakeCoord: fc}
		o.Coordinator = pc
		o.NodeName = "a"
	})
	lease.now = h.clock.Now
	h.cfg.MaintenanceStart, h.cfg.MaintenanceEnd = "00:00", "00:00"
	h.active = 0

	// First check stages 2.0.0, takes lease, starts drain, calls PropagateDrain,
	// and holds in StateDraining for DefaultDrainPropagationGrace (5s) even at 0 sessions.
	h.clock.Advance(DefaultFirstCheckDelay)
	h.m.step(context.Background())

	if pc.propagateCount() != 1 {
		t.Fatalf("PropagateDrain calls = %d, want 1", pc.propagateCount())
	}
	if !pc.isDraining() {
		t.Fatal("expected coordinator to be draining")
	}
	if st := h.m.Status(); st.State != StateDraining || len(h.applied) != 0 {
		t.Fatalf("immediately after drain start: state=%s applied=%v", st.State, h.applied)
	}

	// Still before 5s grace: must not apply yet.
	h.clock.Advance(DefaultDrainPropagationGrace - time.Second)
	h.m.step(context.Background())
	if st := h.m.Status(); st.State != StateDraining || len(h.applied) != 0 {
		t.Fatalf("before grace elapsed: state=%s applied=%v", st.State, h.applied)
	}
	if pc.propagateCount() != 1 {
		t.Fatalf("PropagateDrain should only run on drain transition, got %d", pc.propagateCount())
	}

	// Once grace has elapsed, zero-session node applies and restarts.
	h.clock.Advance(time.Second)
	h.m.step(context.Background())
	if len(h.applied) != 1 || len(h.restarts) != 1 {
		t.Fatalf("after grace elapsed: applied=%v restarts=%v state=%s", h.applied, h.restarts, h.state())
	}
	if lease.current() != "a" {
		t.Fatalf("lease holder = %q, want a", lease.current())
	}
}

func TestDrainPropagationGraceDisabledWhenNegative(t *testing.T) {
	lease := &fakeLease{ttl: 20 * time.Minute}
	var pc *propagatingCoord
	h := newHarness(t, func(o *ManagerOptions) {
		fc := &fakeCoord{lease: lease, node: "a"}
		pc = &propagatingCoord{fakeCoord: fc}
		o.Coordinator = pc
		o.NodeName = "a"
		o.DrainPropagationGrace = -1
	})
	lease.now = h.clock.Now
	h.cfg.MaintenanceStart, h.cfg.MaintenanceEnd = "00:00", "00:00"
	h.active = 0

	h.clock.Advance(DefaultFirstCheckDelay)
	h.m.step(context.Background())

	if pc.propagateCount() != 1 {
		t.Fatalf("PropagateDrain calls = %d, want 1", pc.propagateCount())
	}
	if len(h.applied) != 1 || len(h.restarts) != 1 {
		t.Fatalf("expected immediate install with negative grace: applied=%v restarts=%v", h.applied, h.restarts)
	}
}

func TestDrainPropagatorErrorIsNonFatal(t *testing.T) {
	lease := &fakeLease{ttl: 20 * time.Minute}
	var pc *propagatingCoord
	var logs bytes.Buffer
	h := newHarness(t, func(o *ManagerOptions) {
		fc := &fakeCoord{lease: lease, node: "a"}
		pc = &propagatingCoord{fakeCoord: fc, propErr: errors.New("heartbeat timeout")}
		o.Coordinator = pc
		o.NodeName = "a"
		o.DrainPropagationGrace = 2 * time.Second
		o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	})
	lease.now = h.clock.Now
	h.cfg.MaintenanceStart, h.cfg.MaintenanceEnd = "00:00", "00:00"
	h.active = 0

	h.clock.Advance(DefaultFirstCheckDelay)
	h.m.step(context.Background())

	if st := h.m.Status(); st.State != StateDraining || len(h.applied) != 0 {
		t.Fatalf("state=%s applied=%v, want draining", st.State, h.applied)
	}
	if !strings.Contains(logs.String(), "propagate draining state") {
		t.Fatalf("expected warning log on PropagateDrain error, got %q", logs.String())
	}

	h.clock.Advance(2 * time.Second)
	h.m.step(context.Background())
	if len(h.applied) != 1 {
		t.Fatalf("expected install after grace despite propagate warning, state=%s", h.state())
	}
}

func TestCoordinateDetectsLostLeaseWhileConfirming(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)}
	lease := &fakeLease{ttl: 20 * time.Minute, now: clock.Now}
	// Another node now holds the cluster update lease.
	if ok, _, err := lease.acquire("b", "2.0.0"); err != nil || !ok {
		t.Fatalf("seed lease for b: ok=%v err=%v", ok, err)
	}

	var logs bytes.Buffer
	a, _ := coordHarness(t, lease, "a", func(o *ManagerOptions) {
		o.Now = clock.Now
		o.CurrentVersion = "2.0.0"
		o.Boot = StartupResult{Confirming: &Pending{From: "1.0.0", To: "2.0.0", AppliedAt: clock.Now()}}
		o.NewClient = func(config.Updates) (Checker, error) { return &fakeChecker{}, nil }
		o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	})

	clock.Advance(DefaultTick)
	a.m.step(context.Background())

	st := a.m.Status()
	if st.Cluster == nil {
		t.Fatal("expected cluster status")
	}
	if st.Cluster.LeaseHeld {
		t.Fatal("node a must not claim LeaseHeld when node b holds the lease")
	}
	if st.Cluster.LeaseHolder != "b" {
		t.Fatalf("LeaseHolder = %q, want b", st.Cluster.LeaseHolder)
	}
	if lease.current() != "b" {
		t.Fatalf("cluster lease holder changed to %q, want b", lease.current())
	}
	if !strings.Contains(logs.String(), "lease held by another node while confirming") {
		t.Fatalf("expected lost-lease warning log, got %q", logs.String())
	}
}
