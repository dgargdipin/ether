package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/sysload"
	"github.com/braedonsaunders/ether/internal/updater"
	"github.com/braedonsaunders/ether/internal/usenet"
)

type fakeRemovableCluster struct {
	*cluster.Solo
	pendingJoin
	nodes      []cluster.Node
	removeErr  error
	removedIDs []string
}

func (f *fakeRemovableCluster) Mode() string { return f.mode() }

func (f *fakeRemovableCluster) AllNodes(ctx context.Context) ([]cluster.Node, error) {
	if f.pending.Load() {
		return f.Solo.AllNodes(ctx)
	}
	return append([]cluster.Node(nil), f.nodes...), nil
}

func (f *fakeRemovableCluster) Nodes(ctx context.Context) ([]cluster.Node, error) {
	if f.pending.Load() {
		return f.Solo.Nodes(ctx)
	}
	var live []cluster.Node
	for _, n := range f.nodes {
		if n.Live {
			live = append(live, n)
		}
	}
	return live, nil
}

func (f *fakeRemovableCluster) RemoveOfflineNode(_ context.Context, id string) error {
	if f.removeErr != nil {
		return f.removeErr
	}
	f.removedIDs = append(f.removedIDs, id)
	return nil
}

type fakeSysloadSource struct {
	samples []sysload.Counters
	idx     int
}

func (s *fakeSysloadSource) Counters(context.Context) (sysload.Counters, error) {
	if len(s.samples) == 0 {
		return sysload.Counters{}, nil
	}
	i := s.idx
	if i >= len(s.samples) {
		i = len(s.samples) - 1
	} else {
		s.idx++
	}
	return s.samples[i], nil
}

func (s *fakeSysloadSource) GPUs(context.Context) ([]sysload.GPU, error) { return nil, nil }

func decodeErrorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	return body.Error.Code
}

func TestRemoveOfflineNodeHandler(t *testing.T) {
	fake := &fakeRemovableCluster{
		Solo: cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "node-self", Name: "Primary"}}, nil),
	}
	fake.holdJoin()
	a, err := New(context.Background(), Options{
		DataDir:        t.TempDir(),
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		fixtureCluster: func(cluster.Cluster) cluster.Cluster { return fake },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	request := func(method, path, body, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://localhost/ether/api"+path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("X-Ether-Request", "1")
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("X-Ether-Admin-Token", token)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, req)
		return w
	}

	// Direct call without owner access context must fail closed.
	directRec := httptest.NewRecorder()
	a.removeOfflineNodeHandler().ServeHTTP(directRec, httptest.NewRequest(http.MethodDelete, "/nodes/peer-1", nil))
	if directRec.Code != http.StatusUnauthorized || decodeErrorCode(t, directRec) != "owner_required" {
		t.Fatalf("direct unauthenticated = %d %s", directRec.Code, directRec.Body.String())
	}

	// Local setup-open request without owner credentials still fails owner check.
	unauth := request(http.MethodDelete, "/cluster/nodes/peer-1", "", "")
	if unauth.Code != http.StatusUnauthorized || decodeErrorCode(t, unauth) != "owner_required" {
		t.Fatalf("setup-open unauthenticated = %d %s", unauth.Code, unauth.Body.String())
	}

	// Create local owner and acquire an admin token.
	setup := request(http.MethodPost, "/setup/local", `{"username":"cluster-owner","password":"cluster-owner-test-password"}`, "")
	if setup.Code != http.StatusOK {
		t.Fatalf("owner setup = %d %s", setup.Code, setup.Body.String())
	}
	var auth struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(setup.Body.Bytes(), &auth); err != nil || auth.Token == "" {
		t.Fatalf("decode owner token: %v %s", err, setup.Body.String())
	}

	// Standalone mode returns 409 not_clustered.
	standaloneRec := request(http.MethodDelete, "/cluster/nodes/peer-1", "", auth.Token)
	if standaloneRec.Code != http.StatusConflict || decodeErrorCode(t, standaloneRec) != "not_clustered" {
		t.Fatalf("standalone = %d %s", standaloneRec.Code, standaloneRec.Body.String())
	}

	fake.join()

	// Clustered but SetupComplete still false returns 409 not_clustered.
	incompleteRec := request(http.MethodDelete, "/cluster/nodes/peer-1", "", auth.Token)
	if incompleteRec.Code != http.StatusConflict || decodeErrorCode(t, incompleteRec) != "not_clustered" {
		t.Fatalf("setup incomplete = %d %s", incompleteRec.Code, incompleteRec.Body.String())
	}

	if err := a.cfg.Update(func(c *config.Config) error { c.SetupComplete = true; return nil }); err != nil {
		t.Fatal(err)
	}

	// Empty/whitespace and overly long node IDs return 400 target_required.
	blankRec := request(http.MethodDelete, "/cluster/nodes/%20", "", auth.Token)
	if blankRec.Code != http.StatusBadRequest || decodeErrorCode(t, blankRec) != "target_required" {
		t.Fatalf("blank id = %d %s", blankRec.Code, blankRec.Body.String())
	}
	longRec := request(http.MethodDelete, "/cluster/nodes/"+strings.Repeat("a", 129), "", auth.Token)
	if longRec.Code != http.StatusBadRequest || decodeErrorCode(t, longRec) != "target_required" {
		t.Fatalf("long id = %d %s", longRec.Code, longRec.Body.String())
	}

	// Removing self returns 409 cannot_remove_self.
	selfRec := request(http.MethodDelete, "/cluster/nodes/node-self", "", auth.Token)
	if selfRec.Code != http.StatusConflict || decodeErrorCode(t, selfRec) != "cannot_remove_self" {
		t.Fatalf("self removal = %d %s", selfRec.Code, selfRec.Body.String())
	}

	// Live peer maps to 409 node_still_live.
	fake.removeErr = cluster.ErrNodeStillLive
	liveRec := request(http.MethodDelete, "/cluster/nodes/peer-live", "", auth.Token)
	if liveRec.Code != http.StatusConflict || decodeErrorCode(t, liveRec) != "node_still_live" {
		t.Fatalf("live peer = %d %s", liveRec.Code, liveRec.Body.String())
	}

	// Missing peer maps to 404 node_not_found.
	fake.removeErr = cluster.ErrNodeNotFound
	missingRec := request(http.MethodDelete, "/cluster/nodes/peer-missing", "", auth.Token)
	if missingRec.Code != http.StatusNotFound || decodeErrorCode(t, missingRec) != "node_not_found" {
		t.Fatalf("missing peer = %d %s", missingRec.Code, missingRec.Body.String())
	}

	// Unexpected error maps to 503 membership_unavailable.
	fake.removeErr = errors.New("database unreachable")
	errRec := request(http.MethodDelete, "/cluster/nodes/peer-err", "", auth.Token)
	if errRec.Code != http.StatusServiceUnavailable || decodeErrorCode(t, errRec) != "membership_unavailable" {
		t.Fatalf("unexpected err = %d %s", errRec.Code, errRec.Body.String())
	}

	// Successful offline removal returns 204 No Content.
	fake.removeErr = nil
	okRec := request(http.MethodDelete, "/cluster/nodes/peer-offline", "", auth.Token)
	if okRec.Code != http.StatusNoContent || okRec.Body.Len() != 0 {
		t.Fatalf("offline removal = %d %q", okRec.Code, okRec.Body.String())
	}
	if !slices.Equal(fake.removedIDs, []string{"peer-offline"}) {
		t.Fatalf("removedIDs = %v, want [peer-offline]", fake.removedIDs)
	}
}

func TestClusterStatusRichPayload(t *testing.T) {
	ctx := context.Background()
	fake := &fakeRemovableCluster{
		Solo: cluster.NewSolo(cluster.Local{
			Identity: cluster.Identity{NodeID: "node-a", Name: "Alpha"},
			Version:  "0.4.2",
		}, nil),
		nodes: []cluster.Node{
			{ID: "node-a", Name: "Alpha", Version: "0.4.2", Live: true, Leader: true},
			{ID: "node-b", Name: "Beta", Version: "0.4.1", Live: true},
			{ID: "node-c", Name: "Offline", Version: "0.3.9", Live: false},
		},
	}
	fake.holdJoin()
	a, err := New(ctx, Options{
		DataDir:        t.TempDir(),
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		fixtureCluster: func(cluster.Cluster) cluster.Cluster { return fake },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	fake.join()
	a.deployment = &deploymentRuntime{autoManaged: false}
	a.updates = &updateState{
		mgr: updater.NewManager(updater.ManagerOptions{
			NewClient: func(config.Updates) (updater.Checker, error) { return staticChecker{}, nil },
			Config: func() config.Updates {
				return config.Updates{Enabled: true, Channel: updater.ChannelStable}
			},
			CurrentVersion: "0.4.2",
			Dir:            a.updatesDir(),
			Target:         filepath.Join(t.TempDir(), "ether"),
			SelfApply:      true,
			Now:            func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) },
			Logger:         a.log,
		}),
	}

	// Acquire an active update lease and insert an unknown future migration.
	lease := &cluster.UpdateLease{DB: a.db, NodeID: "node-b", TTL: 10 * time.Minute}
	acquired, err := lease.Acquire(ctx, "0.4.2")
	if err != nil || !acquired {
		t.Fatalf("lease.Acquire = (%v, %v)", acquired, err)
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO schema_migrations(component, version) VALUES (?, ?)`, "future_component", 99); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	a.clusterHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d %s", rec.Code, rec.Body.String())
	}

	var st clusterStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.DeploymentManaged {
		t.Fatal("DeploymentManaged = false, want true for explicit deployment")
	}
	if !st.SelfUpdateSupported {
		t.Fatal("SelfUpdateSupported = false, want true when updater supports self-apply")
	}
	if st.Upgrade == nil {
		t.Fatal("Upgrade = nil, want populated UpgradeSummary")
	}
	if st.Upgrade.LatestVersion != "0.4.2" || !st.Upgrade.Skewed || !st.Upgrade.SchemaAhead {
		t.Fatalf("Upgrade = %+v", st.Upgrade)
	}
	if !slices.Equal(st.Upgrade.BehindNodes, []string{"Beta"}) {
		t.Fatalf("BehindNodes = %v, want [Beta]", st.Upgrade.BehindNodes)
	}
	if st.Upgrade.Lease == nil || st.Upgrade.Lease.NodeID != "node-b" || st.Upgrade.Lease.NodeName != "Beta" || st.Upgrade.Lease.Version != "0.4.2" {
		t.Fatalf("Upgrade.Lease = %+v", st.Upgrade.Lease)
	}

	// Auto-managed deployment + notify-only updater flip both flags to false.
	a.deployment = &deploymentRuntime{autoManaged: true}
	a.updates = &updateState{
		mgr: updater.NewManager(updater.ManagerOptions{
			NewClient: func(config.Updates) (updater.Checker, error) { return staticChecker{}, nil },
			Config: func() config.Updates {
				return config.Updates{Enabled: true, Channel: updater.ChannelStable}
			},
			CurrentVersion: "0.4.2",
			Dir:            a.updatesDir(),
			Target:         filepath.Join(t.TempDir(), "ether"),
			SelfApply:      false,
			NotifyReason:   "container",
			Now:            func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) },
			Logger:         a.log,
		}),
	}
	rec2 := httptest.NewRecorder()
	a.clusterHandler().ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("second GET / = %d %s", rec2.Code, rec2.Body.String())
	}
	var st2 clusterStatus
	if err := json.Unmarshal(rec2.Body.Bytes(), &st2); err != nil {
		t.Fatal(err)
	}
	if st2.DeploymentManaged || st2.SelfUpdateSupported {
		t.Fatalf("expected DeploymentManaged=false SelfUpdateSupported=false, got %+v", st2)
	}
}

func TestFullServerAndSpecialistDiagnosticsTelemetry(t *testing.T) {
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Transcode.MaxTranscodes = 4
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	now := t0
	src := &fakeSysloadSource{
		samples: []sysload.Counters{
			{CPUBusy: 10, CPUTotal: 100, MemUsed: 4 << 30, MemTotal: 16 << 30},
			{CPUBusy: 15, CPUTotal: 120, MemUsed: 6 << 30, MemTotal: 16 << 30},
		},
	}
	sampler := sysload.New(sysload.Options{
		Source:     src,
		Interval:   2 * time.Second,
		DisableGPU: true,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:        func() time.Time { return now },
	})
	sampler.Sample(context.Background())
	now = t0.Add(2 * time.Second)
	sampler.Sample(context.Background())

	fetcher := usenet.New([]config.UsenetProvider{
		{ID: "p1", Name: "Primary", Host: "127.0.0.1", Port: 119, Connections: 10, Enabled: true},
		{ID: "p2", Name: "Backup", Host: "127.0.0.1", Port: 119, Connections: 6, Enabled: true},
	}, usenet.Options{
		MinIdle: -1,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	defer fetcher.Close()

	tc := &fakeDiagTranscoder{
		used:   2,
		remote: 1,
		hw:     core.HWAccel{Name: "videotoolbox", Encoders: []string{"h264_videotoolbox", "hevc_videotoolbox"}},
	}
	solo := cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "node-1", Name: "Node1"}}, nil)
	member := &clockedCluster{
		Cluster: solo,
		clock:   cluster.ClockStatus{Ready: true, ClockSkew: 3 * time.Millisecond, SampledAt: now},
	}

	a := &App{
		cluster: member,
		cfg:     cfg,
		load:    sampler,
		fetcher: fetcher,
		opts:    Options{FixtureTranscoder: tc},
	}
	a.serving.Store(true)

	// Auto-managed full server populates CPU, memory, transcode, and source diagnostics.
	d := a.nodeDiagnostics()
	if d == nil {
		t.Fatal("expected non-nil full-server diagnostics")
	}
	if d.CPUPercent == nil || *d.CPUPercent != 25 {
		t.Fatalf("CPUPercent = %v, want 25", d.CPUPercent)
	}
	if d.MemoryUsedBytes == nil || *d.MemoryUsedBytes != 6<<30 {
		t.Fatalf("MemoryUsedBytes = %v, want %d", d.MemoryUsedBytes, uint64(6<<30))
	}
	if d.MemoryTotalBytes == nil || *d.MemoryTotalBytes != 16<<30 {
		t.Fatalf("MemoryTotalBytes = %v, want %d", d.MemoryTotalBytes, uint64(16<<30))
	}
	if d.TranscodeCapacity == nil || *d.TranscodeCapacity != 4 {
		t.Fatalf("TranscodeCapacity = %v, want 4", d.TranscodeCapacity)
	}
	if d.Transcodes == nil || *d.Transcodes != 2 {
		t.Fatalf("Transcodes = %v, want 2", d.Transcodes)
	}
	if d.RemoteTranscodes == nil || *d.RemoteTranscodes != 1 {
		t.Fatalf("RemoteTranscodes = %v, want 1", d.RemoteTranscodes)
	}
	if !slices.Equal(d.Codecs, []string{"h264_videotoolbox", "hevc_videotoolbox"}) {
		t.Fatalf("Codecs = %v", d.Codecs)
	}
	if d.SourceConnections == nil || *d.SourceConnections != 0 {
		t.Fatalf("SourceConnections = %v, want 0", d.SourceConnections)
	}
	if d.SourceConnectionCapacity == nil || *d.SourceConnectionCapacity != 16 {
		t.Fatalf("SourceConnectionCapacity = %v, want 16", d.SourceConnectionCapacity)
	}

	// Specialist deployment diagnostics also populate CPU and memory when a.load != nil.
	p := &deploymentRuntime{
		settings: clusterconfig.Deployment{
			Roles:    config.NodeRoles{config.RoleSource},
			Capacity: 3,
		},
	}
	p.ready.Store(true)
	p.quotaOpen.Store(true)
	a.deployment = p
	sd := a.nodeDiagnostics()
	if sd == nil {
		t.Fatal("expected non-nil specialist diagnostics")
	}
	if sd.CPUPercent == nil || *sd.CPUPercent != 25 {
		t.Fatalf("specialist CPUPercent = %v, want 25", sd.CPUPercent)
	}
	if sd.MemoryUsedBytes == nil || *sd.MemoryUsedBytes != 6<<30 {
		t.Fatalf("specialist MemoryUsedBytes = %v, want %d", sd.MemoryUsedBytes, uint64(6<<30))
	}
	if sd.MemoryTotalBytes == nil || *sd.MemoryTotalBytes != 16<<30 {
		t.Fatalf("specialist MemoryTotalBytes = %v, want %d", sd.MemoryTotalBytes, uint64(16<<30))
	}
	if sd.SourceConnectionCapacity == nil || *sd.SourceConnectionCapacity != 16 {
		t.Fatalf("specialist SourceConnectionCapacity = %v, want 16", sd.SourceConnectionCapacity)
	}
}
