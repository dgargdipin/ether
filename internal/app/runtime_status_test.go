package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/placement"
)

type runtimeNodeSampler func(context.Context) (hoststat.NodeReading, error)

func (f runtimeNodeSampler) Sample(ctx context.Context) (hoststat.NodeReading, error) { return f(ctx) }

func TestSelfRuntimeSnapshotIdentityAbsenceAndRetainedSamples(t *testing.T) {
	self := cluster.Node{ID: "exact-self", Incarnation: "exact-boot"}
	if got := (&App{}).selfRuntimeSnapshot(self); got != nil {
		t.Fatal("standalone invented deployment status")
	}
	raw, err := json.Marshal(clusterStatus{})
	if err != nil || strings.Contains(string(raw), "selfRuntime") {
		t.Fatal("unknown runtime was not omitted")
	}
	p := &deploymentRuntime{}
	a := &App{deployment: p}
	if a.selfRuntimeSnapshot(cluster.Node{}) != nil {
		t.Fatal("snapshot without exact identity")
	}
	p.protocol.Store(1)
	p.started.Store(true)
	p.ready.Store(true)
	p.quotaOpen.Store(true)
	old := time.Now().Add(-time.Hour).UTC()
	p.quota.Store(&runtimeQuotaSnapshot{SampledAt: old, Status: placement.QuotaStatus{Capacity: 4096, Matches: true}})
	now := old
	value := uint64(42)
	p.telemetry, err = hoststat.NewNodeResources(hoststat.NodeOptions{Now: func() time.Time { return now }, Sampler: runtimeNodeSampler(func(context.Context) (hoststat.NodeReading, error) {
		return hoststat.NodeReading{ProcessRSSBytes: hoststat.Metric[uint64]{Value: &value, At: old, State: hoststat.Available}}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = p.telemetry.Run(ctx) }()
	deadline := time.Now().Add(time.Second)
	for p.telemetry.Snapshot().ProcessRSSBytes.Value == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	now = old.Add(time.Hour) // The sampler has joined; cached samples must age.
	st := a.selfRuntimeSnapshot(self)
	if st.NodeID != self.ID || st.Boot != self.Incarnation || st.Protocol != 1 || !st.Started || !st.ReadyExisting || !st.AcceptingNew || st.Draining {
		t.Fatalf("wrong local status: %+v", st)
	}
	if st.RuntimeSampledAt.Before(now.Add(-time.Minute)) || st.Quota == nil || !st.Quota.SampledAt.Equal(old) {
		t.Fatal("response time refreshed retained quota time")
	}
	if st.Resources == nil || !st.Resources.ProcessRSSBytes.At.Equal(old) || st.Resources.ProcessRSSBytes.State != hoststat.Stale {
		t.Fatal("resource sample age was replaced by response time")
	}
	st.Quota.Status.Capacity = 1
	*st.Resources.ProcessRSSBytes.Value = 1
	if p.quota.Load().Status.Capacity != 4096 || *p.telemetry.Snapshot().ProcessRSSBytes.Value != 42 {
		t.Fatal("snapshot shares mutable retained data")
	}
	a.draining.Store(true)
	st = a.selfRuntimeSnapshot(self)
	if !st.ReadyExisting || !st.Draining || st.AcceptingNew {
		t.Fatal("drain confused reachability and admission")
	}
	p.quotaOpen.Store(false)
	a.draining.Store(false)
	if a.selfRuntimeSnapshot(self).AcceptingNew {
		t.Fatal("retained quota sample overrode current admission failure")
	}
}

// clockedCluster is a Postgres-mode member with a controllable clock sample.
type clockedCluster struct {
	cluster.Cluster
	clock cluster.ClockStatus
	beats int
}

func (c *clockedCluster) Mode() string                     { return cluster.ModePostgres }
func (c *clockedCluster) ClockStatus() cluster.ClockStatus { return c.clock }
func (c *clockedCluster) Beat()                            { c.beats++ }

// A cluster node started without a deployment file (Docker, desktop, binary)
// must still publish readiness, or the console shows "Playback readiness is
// not reported" for every node.
func TestFullServerClusterNodePublishesReadiness(t *testing.T) {
	solo := cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "self"}}, nil)
	if got := (&App{cluster: solo}).nodeDiagnostics(); got != nil {
		t.Fatalf("standalone server published cluster diagnostics: %+v", got)
	}

	clockSampledAt := time.Unix(1, 0).UTC()
	// Without a deployment file, buildCluster leaves ClockBoundKnown=false and
	// Bound=0, so cluster.Postgres.ClockStatus() always reports Ready=false
	// even with small skew.
	member := &clockedCluster{
		Cluster: solo,
		clock:   cluster.ClockStatus{Ready: false, Reason: "clock_skew", ClockSkew: 12 * time.Millisecond, SampledAt: clockSampledAt},
	}
	a := &App{cluster: member}
	d := a.nodeDiagnostics()
	if d == nil {
		t.Fatal("full-server cluster node published no diagnostics")
	}
	if d.ReadyExisting || d.AcceptingNew || d.Draining || d.SampledAt.IsZero() {
		t.Fatalf("node reported ready before its listener opened: %+v", d)
	}

	a.markPublicReady()
	if member.beats != 1 {
		t.Fatalf("markPublicReady did not trigger immediate heartbeat: beats=%d", member.beats)
	}
	d = a.nodeDiagnostics()
	if !d.ReadyExisting || !d.AcceptingNew || d.Draining || d.ReadinessReason != "" || d.Clock == nil || d.Clock.ClockSkew != 12*time.Millisecond {
		t.Fatalf("serving node with normal skew not ready: %+v", d)
	}
	if !d.Clock.SampledAt.Equal(clockSampledAt) || d.SampledAt.IsZero() || d.SampledAt.Equal(clockSampledAt) {
		t.Fatalf("diagnostics did not keep the observation and publication times separate: %+v", d)
	}

	// Unsampled clock omits d.Clock rather than emitting a zero timestamp.
	member.clock = cluster.ClockStatus{Ready: false, Reason: "clock_skew"}
	d = a.nodeDiagnostics()
	if !d.ReadyExisting || !d.AcceptingNew || d.ReadinessReason != "" || d.Clock != nil {
		t.Fatalf("unsampled clock produced stale/false skew: %+v", d)
	}

	a.draining.Store(true)
	d = a.nodeDiagnostics()
	if !d.ReadyExisting || d.AcceptingNew || !d.Draining {
		t.Fatalf("drain confused reachability and admission: %+v", d)
	}
	a.draining.Store(false)

	member.clock = cluster.ClockStatus{Ready: false, Reason: "clock_skew", ClockSkew: 5 * time.Second, SampledAt: clockSampledAt}
	d = a.nodeDiagnostics()
	if !d.ReadyExisting || !d.AcceptingNew || d.ReadinessReason != "clock_skew" || d.Clock == nil || d.Clock.ClockSkew != 5*time.Second {
		t.Fatalf("clock skew not reported: %+v", d)
	}

	member.clock = cluster.ClockStatus{Ready: false, Reason: "clock_skew", ClockSkew: -5 * time.Second, SampledAt: clockSampledAt}
	d = a.nodeDiagnostics()
	if !d.ReadyExisting || !d.AcceptingNew || d.ReadinessReason != "clock_skew" {
		t.Fatalf("negative clock skew not reported: %+v", d)
	}

	a.serving.Store(false)
	if d = a.nodeDiagnostics(); d.ReadyExisting || d.AcceptingNew {
		t.Fatalf("stopped listener still reported ready: %+v", d)
	}
}

// An auto-managed specialist never opens the full server's public listener,
// so its Cluster status comes from its private runtime (#1726).
func TestAutoManagedLiveTVSpecialistReportsPrivateReadiness(t *testing.T) {
	solo := cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "livetv-node"}}, nil)
	member := &clockedCluster{
		Cluster: solo,
		clock:   cluster.ClockStatus{Ready: true, BoundKnown: true, Bound: 2 * time.Second, ClockSkew: 5 * time.Millisecond, SampledAt: time.Now().UTC()},
	}
	p := &deploymentRuntime{autoManaged: true, settings: clusterconfig.Deployment{Roles: config.NodeRoles{config.RoleLiveTV}}}
	a := &App{cluster: member, deployment: p, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	self := member.Self()

	a.recordPrivateReadiness(privateReadinessSnapshot{reason: readinessPublication})
	d := a.nodeDiagnostics()
	if d == nil || d.ReadyExisting || d.AcceptingNew || d.ReadinessReason != string(readinessPublication) {
		t.Fatalf("specialist reported ready before its private runtime was: %+v", d)
	}
	if st := a.selfRuntimeSnapshot(self); st == nil || st.ReadyExisting || st.AcceptingNew {
		t.Fatalf("specialist runtime snapshot reported ready before its private runtime was: %+v", st)
	}

	// Private readiness restored; the public listener stays closed.
	p.ready.Store(true)
	p.quotaOpen.Store(true)
	a.recordPrivateReadiness(privateReadinessSnapshot{})
	d = a.nodeDiagnostics()
	if d == nil || !d.ReadyExisting || !d.AcceptingNew || d.Draining || d.ReadinessReason != "" || d.Clock == nil || !d.Clock.Ready {
		t.Fatalf("ready specialist still shows a problem: %+v", d)
	}
	if st := a.selfRuntimeSnapshot(self); st == nil || !st.ReadyExisting || !st.AcceptingNew {
		t.Fatalf("ready specialist runtime snapshot not ready: %+v", st)
	}

	a.draining.Store(true)
	if d = a.nodeDiagnostics(); !d.ReadyExisting || d.AcceptingNew || !d.Draining {
		t.Fatalf("drain confused reachability and admission: %+v", d)
	}
	a.draining.Store(false)

	member.clock = cluster.ClockStatus{Ready: false, BoundKnown: true, Bound: 2 * time.Second, ClockSkew: 5 * time.Second, SampledAt: time.Now().UTC()}
	if d = a.nodeDiagnostics(); !d.ReadyExisting || d.AcceptingNew || d.ReadinessReason != "clock_skew" {
		t.Fatalf("specialist clock gate not reported: %+v", d)
	}

	// An auto-managed full server still reports its public listener, whatever
	// its optional private offload runtime says.
	full := &deploymentRuntime{autoManaged: true, settings: clusterconfig.Deployment{Roles: config.NodeRoles{config.RoleServer, config.RoleSource, config.RoleTranscode, config.RoleDelivery, config.RoleBackground}}}
	full.ready.Store(true)
	full.quotaOpen.Store(true)
	member.clock = cluster.ClockStatus{Ready: true, BoundKnown: true, Bound: 2 * time.Second, SampledAt: time.Now().UTC()}
	b := &App{cluster: member, deployment: full}
	if d = b.nodeDiagnostics(); d.ReadyExisting || d.AcceptingNew {
		t.Fatalf("full server reported ready before its listener opened: %+v", d)
	}
	if b.selfRuntimeSnapshot(self) != nil {
		t.Fatal("full server published its offload runtime as the node runtime")
	}
	b.serving.Store(true)
	if d = b.nodeDiagnostics(); !d.ReadyExisting || !d.AcceptingNew {
		t.Fatalf("serving full server not ready: %+v", d)
	}
}
