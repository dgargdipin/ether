package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/nodecontrol"
)

type fakeActionCluster struct {
	mu            sync.Mutex
	self          cluster.Node
	nodes         []cluster.Node
	leader        bool
	stepDownCalls int
}

var _ cluster.Cluster = (*fakeActionCluster)(nil)

func (f *fakeActionCluster) Mode() string { return cluster.ModePostgres }
func (f *fakeActionCluster) Self() cluster.Node {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.self
}
func (f *fakeActionCluster) IsLeader() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.leader
}
func (f *fakeActionCluster) Epoch() int64 { return 1 }
func (f *fakeActionCluster) OnLeaderChange(func(bool)) func() {
	return func() {}
}
func (f *fakeActionCluster) RunAsLeader(context.Context, string, func(context.Context)) {}
func (f *fakeActionCluster) Publish(context.Context, string, []byte) error              { return nil }
func (f *fakeActionCluster) Subscribe(string, func([]byte)) func()                      { return func() {} }
func (f *fakeActionCluster) Nodes(context.Context) ([]cluster.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.nodes), nil
}
func (f *fakeActionCluster) AllNodes(ctx context.Context) ([]cluster.Node, error) {
	return f.Nodes(ctx)
}
func (f *fakeActionCluster) Start(context.Context) error { return nil }
func (f *fakeActionCluster) Close() error                { return nil }
func (f *fakeActionCluster) SetName(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.self.Name = name
	for i := range f.nodes {
		if f.nodes[i].ID == f.self.ID {
			f.nodes[i].Name = name
		}
	}
}
func (f *fakeActionCluster) StepDown(context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stepDownCalls++
	f.leader = false
	f.self.Leader = false
}

func TestDrainStateRoleChangeAndReason(t *testing.T) {
	a := &App{}
	if got := a.drainReason(); got != "" {
		t.Fatalf("initial drainReason() = %q, want empty", got)
	}
	a.setDrainOwner(drainOwnerManual, true)
	if got := a.drainReason(); got != "manual" {
		t.Fatalf("manual drainReason() = %q, want manual", got)
	}
	a.setDrainOwner(drainOwnerCLI, true)
	if got := a.drainReason(); got != "cli" {
		t.Fatalf("cli drainReason() = %q, want cli", got)
	}
	a.setDrainOwner(drainOwnerShutdown, true)
	if got := a.drainReason(); got != "shutdown" {
		t.Fatalf("shutdown drainReason() = %q, want shutdown", got)
	}
	a.setDrainOwner(drainOwnerRoleChange, true)
	if got := a.drainReason(); got != "role_change" {
		t.Fatalf("role_change drainReason() = %q, want role_change", got)
	}
	if msg := a.drainConflictMessage(false); msg != "A role change controls this node's maintenance state." {
		t.Fatalf("drainConflictMessage(role_change) = %q", msg)
	}
	a.setDrainOwner(drainOwnerUpdater, true)
	if got := a.drainReason(); got != "updater" {
		t.Fatalf("updater drainReason() = %q, want updater", got)
	}
}

func TestNodeControlManualDrainAndSafety(t *testing.T) {
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	self := cluster.Node{ID: "node-a", Name: "alpha", Incarnation: "boot-a", Live: true, Leader: true}
	peer := cluster.Node{ID: "node-b", Name: "beta", Incarnation: "boot-b", Live: true}
	fc := &fakeActionCluster{self: self, nodes: []cluster.Node{self, peer}, leader: true}
	a := &App{cfg: cfg, cluster: fc, egress: &egressIP{}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	tgt := nodeControlTarget{a}

	obs, caps := tgt.Observe()
	cap := findNodeCap(t, caps, "draining")
	if !cap.Supported || cap.Reason != "manual_maintenance" || obs.Draining || obs.DrainingReason != "" {
		t.Fatalf("initial drain state: cap=%+v obs=%+v", cap, obs)
	}

	// Refuse draining the last serving node when the only peer is already draining.
	fc.nodes = []cluster.Node{self, {ID: "node-b", Name: "beta", Incarnation: "boot-b", Live: true, Draining: true}}
	on := true
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{Draining: &on}); code != "last_serving_node" {
		t.Fatalf("Apply(draining=true) with draining peer = %q, want last_serving_node", code)
	}
	if a.nodeDraining() {
		t.Fatal("nodeDraining() = true after last_serving_node refusal")
	}

	// With a healthy serving peer, manual drain succeeds and steps down leader.
	fc.nodes = []cluster.Node{self, peer}
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{Draining: &on}); code != "" {
		t.Fatalf("Apply(draining=true) = %q, want empty", code)
	}
	obs, _ = tgt.Observe()
	if !obs.Draining || obs.DrainingReason != "manual" {
		t.Fatalf("obs after drain = %+v, want Draining=true DrainingReason=manual", obs)
	}
	if fc.stepDownCalls != 1 {
		t.Fatalf("stepDownCalls = %d, want 1", fc.stepDownCalls)
	}

	// Undrain succeeds when only manual owner is active.
	off := false
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{Draining: &off}); code != "" {
		t.Fatalf("Apply(draining=false) = %q, want empty", code)
	}
	if a.nodeDraining() {
		t.Fatal("nodeDraining() = true after manual undrain")
	}

	// Refuse undrain when controlled by updater or role_change.
	a.setDrainOwner(drainOwnerUpdater, true)
	_, caps = tgt.Observe()
	cap = findNodeCap(t, caps, "draining")
	if cap.Supported || cap.Reason != "rolling_update_active" {
		t.Fatalf("updater drain cap = %+v, want unsupported rolling_update_active", cap)
	}
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{Draining: &off}); code != "controlled_by_other_operation" {
		t.Fatalf("Apply(draining=false) under updater = %q, want controlled_by_other_operation", code)
	}
	a.setDrainOwner(drainOwnerUpdater, false)
	a.setDrainOwner(drainOwnerRoleChange, true)
	_, caps = tgt.Observe()
	cap = findNodeCap(t, caps, "draining")
	if cap.Supported || cap.Reason != "controlled_by_other_operation" {
		t.Fatalf("role_change drain cap = %+v, want unsupported controlled_by_other_operation", cap)
	}
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{Draining: &off}); code != "controlled_by_other_operation" {
		t.Fatalf("Apply(draining=false) under role_change = %q, want controlled_by_other_operation", code)
	}
}

func TestNodeControlRenameAndEnvLock(t *testing.T) {
	t.Setenv("ETHER_NODE_NAME", "")
	dataDir := t.TempDir()
	idPath := filepath.Join(dataDir, cluster.NodeFile)
	if err := os.WriteFile(idPath, []byte(`{"nodeId":"fixed-node-id","name":"old-name"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	self := cluster.Node{ID: "fixed-node-id", Name: "old-name", Incarnation: "boot-1", Live: true}
	fc := &fakeActionCluster{self: self, nodes: []cluster.Node{self}}
	a := &App{opts: Options{DataDir: dataDir}, cfg: cfg, cluster: fc, egress: &egressIP{}}
	tgt := nodeControlTarget{a}

	_, caps := tgt.Observe()
	cap := findNodeCap(t, caps, "name")
	if !cap.Supported || cap.Reason != "node_identity" {
		t.Fatalf("name cap = %+v, want supported node_identity", cap)
	}

	next := "  living-room  "
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{Name: &next}); code != "" {
		t.Fatalf("Apply(name) = %q, want empty", code)
	}
	obs, _ := tgt.Observe()
	if obs.Name != "living-room" {
		t.Fatalf("obs.Name = %q, want living-room", obs.Name)
	}
	raw, err := os.ReadFile(idPath)
	if err != nil {
		t.Fatal(err)
	}
	var persisted cluster.Identity
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.NodeID != "fixed-node-id" || persisted.Name != "living-room" {
		t.Fatalf("persisted node.json = %+v, want NodeID=fixed-node-id Name=living-room", persisted)
	}

	t.Setenv("ETHER_NODE_NAME", "env-pinned")
	_, caps = tgt.Observe()
	cap = findNodeCap(t, caps, "name")
	if cap.Supported || cap.Reason != "env_locked" {
		t.Fatalf("env-locked name cap = %+v, want unsupported env_locked", cap)
	}
	other := "ignored"
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{Name: &other}); code != "env_locked" {
		t.Fatalf("Apply(name) while env locked = %q, want env_locked", code)
	}
}

func TestNodeControlStepDown(t *testing.T) {
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	self := cluster.Node{ID: "node-a", Name: "alpha", Incarnation: "boot-a", Live: true}
	peer := cluster.Node{ID: "node-b", Name: "beta", Incarnation: "boot-b", Live: true}
	fc := &fakeActionCluster{self: self, nodes: []cluster.Node{self}, leader: false}
	a := &App{cfg: cfg, cluster: fc, egress: &egressIP{}}
	tgt := nodeControlTarget{a}

	_, caps := tgt.Observe()
	cap := findNodeCap(t, caps, "stepDown")
	if cap.Supported || cap.Reason != "not_leader" {
		t.Fatalf("follower stepDown cap = %+v, want unsupported not_leader", cap)
	}
	yes := true
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{StepDown: &yes}); code != "not_leader" {
		t.Fatalf("Apply(stepDown) as follower = %q, want not_leader", code)
	}

	fc.leader = true
	_, caps = tgt.Observe()
	cap = findNodeCap(t, caps, "stepDown")
	if !cap.Supported || cap.Reason != "leader_handoff" {
		t.Fatalf("leader stepDown cap = %+v, want supported leader_handoff", cap)
	}
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{StepDown: &yes}); code != "no_eligible_peer" {
		t.Fatalf("Apply(stepDown) alone = %q, want no_eligible_peer", code)
	}

	fc.nodes = []cluster.Node{self, peer}
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{StepDown: &yes}); code != "" {
		t.Fatalf("Apply(stepDown) with peer = %q, want empty", code)
	}
	if fc.stepDownCalls != 1 {
		t.Fatalf("stepDownCalls = %d, want 1", fc.stepDownCalls)
	}
}

func TestNodeControlRolesSafetyAndPendingMarker(t *testing.T) {
	t.Setenv(config.NodeRolesEnv, "")
	dataDir := t.TempDir()
	cfg, err := config.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	self := cluster.Node{ID: "node-a", Name: "alpha", Incarnation: "boot-a", Live: true, Leader: true}
	peer := cluster.Node{ID: "node-b", Name: "beta", Incarnation: "boot-b", Live: true}
	fc := &fakeActionCluster{self: self, nodes: []cluster.Node{self}, leader: true}
	tc := newTestTranscodeManagerForNodeControl(t, true)
	a := &App{
		opts:       Options{DataDir: dataDir},
		cfg:        cfg,
		cluster:    fc,
		transcoder: tc,
		deployment: &deploymentRuntime{autoManaged: false},
		egress:     &egressIP{},
		log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	tgt := nodeControlTarget{a}

	// Deployment-managed refuses role changes.
	_, caps := tgt.Observe()
	cap := findNodeCap(t, caps, "roles")
	if cap.Supported || cap.Reason != "deployment_managed" {
		t.Fatalf("deployment-managed roles cap = %+v, want unsupported deployment_managed", cap)
	}
	transcodeRole := config.NodeRoles{config.RoleTranscode}
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{Roles: &transcodeRole}); code != "deployment_managed" {
		t.Fatalf("Apply(roles) deployment_managed = %q", code)
	}

	// Auto-managed checks invalid_role and last_serving_node.
	a.deployment = &deploymentRuntime{autoManaged: true}
	_, caps = tgt.Observe()
	cap = findNodeCap(t, caps, "roles")
	if !cap.Supported || cap.Reason != "auto_cluster_role" {
		t.Fatalf("auto roles cap = %+v, want supported auto_cluster_role", cap)
	}
	badRole := config.NodeRoles{config.RoleBackground}
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{Roles: &badRole}); code != "invalid_role" {
		t.Fatalf("Apply(roles=background) = %q, want invalid_role", code)
	}
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{Roles: &transcodeRole}); code != "last_serving_node" {
		t.Fatalf("Apply(roles=transcode) without peer = %q, want last_serving_node", code)
	}

	// Missing ffmpeg refuses transcode role.
	fc.nodes = []cluster.Node{self, peer}
	a.transcoder = nil
	if err := cfg.Update(func(c *config.Config) error {
		c.Transcode.FFmpegPath = filepath.Join(t.TempDir(), "missing-ffmpeg")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{Roles: &transcodeRole}); code != "ffmpeg_missing" {
		t.Fatalf("Apply(roles=transcode) missing ffmpeg = %q, want ffmpeg_missing", code)
	}

	// Loopback bind without internalAddress refuses specialist role.
	a.transcoder = tc
	if err := cfg.Update(func(c *config.Config) error {
		c.Transcode.FFmpegPath = ""
		c.Server.BindAddress = "127.0.0.1"
		c.Server.InternalAddress = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if code := tgt.Apply(context.Background(), nodecontrol.Patch{Roles: &transcodeRole}); code != "loopback_bind_requires_internal_address" {
		t.Fatalf("Apply(roles=transcode) loopback = %q, want loopback_bind_requires_internal_address", code)
	}

	// Clear loopback block and execute role transition.
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.BindAddress = "0.0.0.0"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	origPoll, origGrace := roleChangePollInterval, roleChangePropagationGrace
	roleChangePollInterval = 10 * time.Millisecond
	roleChangePropagationGrace = 0
	t.Cleanup(func() {
		roleChangePollInterval = origPoll
		roleChangePropagationGrace = origGrace
	})
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.bindRestart(runCtx, cancel)

	if code := tgt.Apply(context.Background(), nodecontrol.Patch{Roles: &transcodeRole}); code != "" {
		t.Fatalf("Apply(roles=transcode) = %q, want empty", code)
	}
	if !slices.Equal(cfg.Get().Server.NodeRoles, transcodeRole) {
		t.Fatalf("persisted roles = %v, want %v", cfg.Get().Server.NodeRoles, transcodeRole)
	}
	markerBytes, err := os.ReadFile(filepath.Join(dataDir, rolePendingFile))
	if err != nil {
		t.Fatalf("read role_pending.json: %v", err)
	}
	var marker rolePendingMarker
	if err := json.Unmarshal(markerBytes, &marker); err != nil {
		t.Fatalf("unmarshal role_pending.json: %v", err)
	}
	if !marker.PreviousRoles.FullServer() || !slices.Equal(marker.TargetRoles, transcodeRole) || marker.CreatedAt.IsZero() {
		t.Fatalf("unexpected role_pending.json: %+v", marker)
	}
	obs, _ := tgt.Observe()
	if !obs.RoleRestartPending || !obs.Draining || obs.DrainingReason != "role_change" {
		t.Fatalf("obs after role change = %+v", obs)
	}
	select {
	case <-runCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected role change restart to cancel run context")
	}
}

func TestNodeRolePreflightAutoVsDeploymentManaged(t *testing.T) {
	t.Setenv(config.NodeRolesEnv, "")
	dataDir := t.TempDir()
	cfg, err := config.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	self := cluster.Node{ID: "node-a", Name: "alpha", Incarnation: "boot-a", Live: true, LastSeen: time.Now().UTC()}
	peer := cluster.Node{ID: "node-b", Name: "beta", Incarnation: "boot-b", Live: true, LastSeen: time.Now().UTC()}
	fc := &fakeActionCluster{self: self, nodes: []cluster.Node{self}}
	tc := newTestTranscodeManagerForNodeControl(t, true)
	a := &App{
		opts:       Options{DataDir: dataDir},
		cfg:        cfg,
		cluster:    fc,
		transcoder: tc,
		deployment: &deploymentRuntime{autoManaged: false},
		egress:     &egressIP{},
	}

	clusterMux := http.NewServeMux()
	clusterMux.Handle("GET /nodes/{id}/role-preflight", a.nodeRolePreflightHandler())
	h := admin.NewHandler(admin.Deps{
		Config:       cfg,
		IsOwnerToken: func(_ context.Context, token string) bool { return token == "owner-tok" },
		Extensions:   map[string]http.Handler{"cluster": clusterMux},
	})

	call := func(query string) (*httptest.ResponseRecorder, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:32400/ether/api/cluster/nodes/node-a/role-preflight?"+query, nil)
		req.RemoteAddr = "127.0.0.1:50000"
		req.Header.Set("X-Ether-Admin-Token", "owner-tok")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec, body
	}

	// Deployment-managed keeps read-only Helm guidance.
	rec, body := call("boot=boot-a&roles=transcode")
	if rec.Code != 200 || body["eligible"] != false || body["executor"] != "none" {
		t.Fatalf("deployment-managed preflight = %d %+v", rec.Code, body)
	}

	// Auto-managed without serving peer flags last_serving_node.
	a.deployment = &deploymentRuntime{autoManaged: true}
	rec, body = call("boot=boot-a&roles=transcode")
	if rec.Code != 200 || body["eligible"] != false || body["executor"] != "nodecontrol" || body["restartSupported"] != false {
		t.Fatalf("auto preflight alone = %d %+v", rec.Code, body)
	}

	// Auto-managed with serving peer and bound restart is eligible.
	fc.nodes = []cluster.Node{self, peer}
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.bindRestart(runCtx, cancel)
	rec, body = call("boot=boot-a&roles=transcode")
	if rec.Code != 200 || body["eligible"] != true || body["executor"] != "nodecontrol" || body["restartSupported"] != true {
		t.Fatalf("auto preflight with peer = %d %+v", rec.Code, body)
	}

	// Invalid roles query returns 400.
	rec, _ = call("boot=boot-a&roles=invalid_role_name")
	if rec.Code != 400 {
		t.Fatalf("invalid roles status = %d, want 400", rec.Code)
	}
}
