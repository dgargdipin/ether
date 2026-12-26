package app

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
)

// newLiveTVPair starts a full server and a joined Live TV-only node on one
// PostgreSQL schema. Neither runs its placement loop.
func newLiveTVPair(t *testing.T) (server, worker *App) {
	t.Helper()
	ctx := t.Context()
	pgURL := clusterSchemaURL(t)
	t.Setenv("ETHER_DEPLOYMENT_FILE", "")
	t.Setenv(config.DatabaseURLEnv, "")
	t.Setenv(config.NodeRolesEnv, "")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	serverDir := t.TempDir()
	serverConfig, err := config.Open(serverDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { serverConfig.Close() })
	if err := serverConfig.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Database = config.Database{Driver: config.DatabasePostgres, URL: pgURL}
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		c.Plex.RemoteAccess = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	server, err = New(ctx, Options{DataDir: serverDir, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	if err := server.startCluster(ctx); err != nil {
		t.Fatal(err)
	}
	token, _, err := clusterconfig.NewToken(ctx, server.db, server.cfg, pgURL, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	workerDir := t.TempDir()
	if _, err := clusterconfig.Join(ctx, clusterconfig.JoinOptions{DataDir: workerDir, Token: token.String()}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.NodeRolesEnv, string(config.RoleLiveTV))
	workerConfig, err := config.Open(workerDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workerConfig.Close() })
	if err := workerConfig.Update(func(c *config.Config) error {
		c.Server.InternalAddress = "https://127.0.0.1"
		c.Server.PrivatePort = 0
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	worker, err = New(ctx, Options{DataDir: workerDir, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { worker.Close() })
	if err := worker.startCluster(ctx); err != nil {
		t.Fatal(err)
	}
	return server, worker
}

func TestLiveTVOnlyNodeAdvertisesPrivateReadiness(t *testing.T) {
	ctx := t.Context()
	server, worker := newLiveTVPair(t)
	defer worker.startLiveTVPlacement(ctx)()
	stopPrivate, err := worker.startPrivateRuntime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stopPrivate()

	workerID := worker.cluster.Self().ID
	waitForAdvertisement := func(assigned bool) {
		t.Helper()
		wait, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			nodes, err := server.cluster.AllNodes(wait)
			if err != nil {
				t.Fatalf("read cluster membership: %v", err)
			}
			for _, node := range nodes {
				if node.ID == workerID && node.Live && node.ProtocolVersion != 0 && node.InternalAddress != "" &&
					node.Caps.Roles.Has(config.RoleLiveTV) && node.Caps.LiveTVWorker == assigned {
					if _, ok := findLiveTVWorker(nodes, workerID, false); ok != assigned {
						t.Fatalf("worker selectable = %t, assigned = %t", ok, assigned)
					}
					return
				}
			}
			select {
			case <-wait.Done():
				t.Fatalf("Live TV node did not advertise readiness (assigned = %t)", assigned)
			case <-ticker.C:
			}
		}
	}
	waitForAdvertisement(true)
	if err := server.cfg.RefreshShared(ctx); err != nil {
		t.Fatal(err)
	}
	if got := server.cfg.Get().LiveTV.NodeID; got != workerID {
		t.Fatalf("automatic Live TV placement = %q, want %q", got, workerID)
	}
	if err := server.cfg.Update(func(c *config.Config) error {
		c.LiveTV.NodeID = ""
		c.LiveTV.ServerNodes = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := worker.cfg.RefreshShared(ctx); err != nil {
		t.Fatal(err)
	}
	waitForAdvertisement(false)
}

func TestLiveTVPlacementNeverSelectsAnUnassignedWorker(t *testing.T) {
	worker := cluster.Node{
		ID: "placed", Live: true, ProtocolVersion: 1, InternalAddress: "https://placed",
		Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleLiveTV}, LiveTVWorker: true},
	}
	backup := worker
	backup.ID = "other"
	for _, test := range []struct {
		name     string
		change   func(*cluster.Node)
		existing bool
		want     bool
	}{
		{name: "ready", want: true},
		{name: "offline", change: func(n *cluster.Node) { n.Live = false }},
		{name: "not assigned", change: func(n *cluster.Node) { n.Caps.LiveTVWorker = false }},
		{name: "without private transport", change: func(n *cluster.Node) { n.ProtocolVersion = 0 }},
		{name: "draining", change: func(n *cluster.Node) { n.Draining = true }},
		{name: "existing stream while draining", change: func(n *cluster.Node) { n.Draining = true }, existing: true, want: true},
		{name: "full server", change: func(n *cluster.Node) { n.Caps.Roles = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			placed := worker
			if test.change != nil {
				test.change(&placed)
			}
			selected, ok := findLiveTVWorker([]cluster.Node{backup, placed}, placed.ID, test.existing)
			if ok != test.want || (ok && selected.ID != placed.ID) {
				t.Fatalf("found %q, available %t, want placed worker available %t", selected.ID, ok, test.want)
			}
		})
	}
}

// stubMembership replaces the membership a node reads, so tests decide
// liveness instead of waiting for heartbeats to age.
type stubMembership struct {
	cluster.Cluster
	nodes func() []cluster.Node
}

func (m *stubMembership) AllNodes(context.Context) ([]cluster.Node, error) { return m.nodes(), nil }
func (m *stubMembership) Nodes(context.Context) ([]cluster.Node, error)    { return m.nodes(), nil }

func TestLiveTVFailsOverToServerAndBackWithOneOwner(t *testing.T) {
	ctx := t.Context()
	server, worker := newLiveTVPair(t)
	serverID, workerID := server.cluster.Self().ID, worker.cluster.Self().ID
	if err := server.cfg.Update(func(c *config.Config) error {
		c.LiveTV.NodeID, c.LiveTV.ServerNodes = workerID, false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := worker.cfg.RefreshShared(ctx); err != nil {
		t.Fatal(err)
	}

	workerLive := true
	nodes := func() []cluster.Node {
		return []cluster.Node{
			{ID: serverID, Live: true, ProtocolVersion: 1, Caps: cluster.Caps{LiveTVPlacement: true}},
			{ID: workerID, Live: workerLive, ProtocolVersion: 1, InternalAddress: "https://127.0.0.1",
				Caps: cluster.Caps{LiveTVPlacement: true, Roles: config.NodeRoles{config.RoleLiveTV}}},
		}
	}
	server.cluster = &stubMembership{Cluster: server.cluster, nodes: nodes}
	worker.cluster = &stubMembership{Cluster: worker.cluster, nodes: nodes}
	serverPlacer, workerPlacer := &liveTVPlacer{a: server}, &liveTVPlacer{a: worker}
	t.Cleanup(serverPlacer.release)
	t.Cleanup(workerPlacer.release)

	type want struct{ serverServes, workerServes, serverWaits, serverRemote bool }
	check := func(step string, w want) {
		t.Helper()
		if server.liveTVWorker.Load() && worker.liveTVWorker.Load() {
			t.Fatalf("%s: both nodes serve Live TV", step)
		}
		got := want{server.liveTVWorker.Load(), worker.liveTVWorker.Load(), server.liveTVLockWait.Load(), server.liveTVRemote()}
		if got != w {
			t.Fatalf("%s: got %+v, want %+v", step, got, w)
		}
		if server.liveTVWorkAllowed() != w.serverServes || worker.liveTVWorkAllowed() != w.workerServes {
			t.Fatalf("%s: work allowed server=%t worker=%t", step, server.liveTVWorkAllowed(), worker.liveTVWorkAllowed())
		}
	}

	workerPlacer.step(ctx)
	serverPlacer.step(ctx)
	check("dedicated node serving", want{workerServes: true, serverRemote: true})

	// The worker stops checking in, but its database session still holds the
	// lock: the server wants Live TV and keeps routing to the worker until
	// the lock is free.
	workerLive = false
	serverPlacer.step(ctx)
	check("worker silent, lock still held", want{workerServes: true, serverWaits: true, serverRemote: true})
	if !server.liveTVStandIn.Load() {
		t.Fatal("server is not standing in for an unavailable worker")
	}

	// The worker process is gone: its session lock is released.
	workerPlacer.release()
	serverPlacer.step(ctx)
	check("failover", want{serverServes: true})
	if got := server.cfg.Get().LiveTV.NodeID; got != workerID {
		t.Fatalf("failover changed the saved Live TV node to %q", got)
	}
	// A worker that is still running but cut off cannot start beside the
	// server.
	workerPlacer.step(ctx)
	check("cut-off worker tries again", want{serverServes: true})
	if !worker.liveTVLockWait.Load() {
		t.Fatal("cut-off worker does not report that it waits for the lock")
	}

	// The worker returns: the server drains and releases, then the worker
	// takes the lock again.
	workerLive = true
	workerPlacer.step(ctx)
	check("worker back, server still serving", want{serverServes: true})
	serverPlacer.step(ctx)
	check("server handed Live TV back", want{serverRemote: true})
	workerPlacer.step(ctx)
	check("failback", want{workerServes: true, serverRemote: true})
	if worker.liveTVLockWait.Load() {
		t.Fatal("worker still reports waiting after taking the lock")
	}
}

func TestDrainingLiveTVNodeHandsOverOnceIdle(t *testing.T) {
	ctx := t.Context()
	server, worker := newLiveTVPair(t)
	serverID, workerID := server.cluster.Self().ID, worker.cluster.Self().ID
	if err := server.cfg.Update(func(c *config.Config) error {
		c.LiveTV.NodeID, c.LiveTV.ServerNodes = workerID, false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := worker.cfg.RefreshShared(ctx); err != nil {
		t.Fatal(err)
	}
	draining := false
	nodes := func() []cluster.Node {
		return []cluster.Node{
			{ID: serverID, Live: true, ProtocolVersion: 1, Caps: cluster.Caps{LiveTVPlacement: true}},
			{ID: workerID, Live: true, Draining: draining, ProtocolVersion: 1, InternalAddress: "https://127.0.0.1",
				Caps: cluster.Caps{LiveTVPlacement: true, Roles: config.NodeRoles{config.RoleLiveTV}}},
		}
	}
	server.cluster = &stubMembership{Cluster: server.cluster, nodes: nodes}
	worker.cluster = &stubMembership{Cluster: worker.cluster, nodes: nodes}
	serverPlacer, workerPlacer := &liveTVPlacer{a: server}, &liveTVPlacer{a: worker}
	t.Cleanup(serverPlacer.release)
	t.Cleanup(workerPlacer.release)

	workerPlacer.step(ctx)
	if !worker.liveTVWorker.Load() {
		t.Fatal("worker did not take Live TV")
	}
	draining = true
	worker.draining.Store(true)
	// No streams or recordings: the draining worker lets go.
	workerPlacer.step(ctx)
	serverPlacer.step(ctx)
	if worker.liveTVWorker.Load() || !server.liveTVWorker.Load() {
		t.Fatalf("draining handover: worker=%t server=%t", worker.liveTVWorker.Load(), server.liveTVWorker.Load())
	}
	// While still draining, the worker does not take Live TV back.
	workerPlacer.step(ctx)
	if worker.liveTVWorker.Load() || worker.liveTVLockWait.Load() {
		t.Fatal("draining worker tried to take Live TV again")
	}
	draining = false
	worker.draining.Store(false)
	serverPlacer.step(ctx)
	workerPlacer.step(ctx)
	if !worker.liveTVWorker.Load() || server.liveTVWorker.Load() {
		t.Fatalf("after drain: worker=%t server=%t", worker.liveTVWorker.Load(), server.liveTVWorker.Load())
	}
}

func TestLiveTVNodeIdleByPlacementIsInactiveNotUnready(t *testing.T) {
	ctx := t.Context()
	server, worker := newLiveTVPair(t)
	workerID := worker.cluster.Self().ID
	place := func(id string) {
		t.Helper()
		if err := server.cfg.Update(func(c *config.Config) error {
			c.LiveTV.NodeID, c.LiveTV.ServerNodes = id, id == ""
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := worker.cfg.RefreshShared(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name      string
		placement string
		ready     bool
		inactive  string
	}{
		{name: "chosen", placement: workerID, ready: true},
		{name: "server nodes", placement: "", ready: true, inactive: "liveTVServerNodes"},
		{name: "another node chosen", placement: "other-livetv", ready: true, inactive: "liveTVOtherNode"},
		// Idle by placement never hides a real readiness failure.
		{name: "idle and not ready", placement: "", inactive: "liveTVServerNodes"},
	} {
		t.Run(test.name, func(t *testing.T) {
			place(test.placement)
			worker.deployment.ready.Store(test.ready)
			d := worker.nodeDiagnostics()
			if d == nil {
				t.Fatal("no diagnostics")
			}
			if d.ReadyExisting != test.ready {
				t.Fatalf("readyExisting = %t, want %t", d.ReadyExisting, test.ready)
			}
			if d.Inactive != (test.inactive != "") || d.InactiveReason != test.inactive {
				t.Fatalf("inactive = %t %q, want %q", d.Inactive, d.InactiveReason, test.inactive)
			}
		})
	}
}

func TestDescribeLiveTVPlacement(t *testing.T) {
	now := time.Now()
	full := func(id string, serving, waiting bool) cluster.Node {
		return cluster.Node{ID: id, Live: true, ProtocolVersion: 1,
			Caps: cluster.Caps{LiveTVPlacement: true, LiveTVWorker: serving, LiveTVWaiting: waiting, LiveTVSessions: 3}}
	}
	tv := func(change func(*cluster.Node)) cluster.Node {
		n := cluster.Node{ID: "tv", Live: true, ProtocolVersion: 1, InternalAddress: "https://tv",
			Caps: cluster.Caps{LiveTVPlacement: true, Roles: config.NodeRoles{config.RoleLiveTV}, LiveTVWorker: true, LiveTVSessions: 2}}
		if change != nil {
			change(&n)
		}
		return n
	}
	offline := func(n *cluster.Node) { n.Live, n.Caps.LiveTVWorker = false, false }
	for _, test := range []struct {
		name     string
		nodes    []cluster.Node
		selected string
		state    string
		reason   string
		servedBy []string
		sessions int
	}{
		{name: "dedicated", nodes: []cluster.Node{full("main", false, false), tv(nil)}, selected: "tv",
			state: "dedicated", servedBy: []string{"tv"}, sessions: 2},
		{name: "server nodes", nodes: []cluster.Node{full("main", true, false)},
			state: "serverNodes", servedBy: []string{"main"}, sessions: 3},
		{name: "failover", nodes: []cluster.Node{full("main", true, false), tv(offline)}, selected: "tv",
			state: "failover", reason: "offline", servedBy: []string{"main"}, sessions: 3},
		{name: "worker missing", nodes: []cluster.Node{full("main", true, false)}, selected: "tv",
			state: "failover", reason: "missing", servedBy: []string{"main"}, sessions: 3},
		{name: "blocked by the lock", nodes: []cluster.Node{full("main", false, true), tv(offline)}, selected: "tv",
			state: "waiting", reason: "offline", servedBy: []string{}},
		{name: "draining worker finishing", nodes: []cluster.Node{full("main", false, true), tv(func(n *cluster.Node) { n.Draining = true })}, selected: "tv",
			state: "handingOver", reason: "draining", servedBy: []string{"tv"}, sessions: 2},
		{name: "worker returning", nodes: []cluster.Node{full("main", true, false), tv(func(n *cluster.Node) { n.Caps.LiveTVWorker, n.Caps.LiveTVWaiting = false, true })}, selected: "tv",
			state: "returning", servedBy: []string{"main"}, sessions: 3},
		{name: "nothing can serve", nodes: []cluster.Node{tv(offline)}, selected: "tv",
			state: "unavailable", reason: "offline", servedBy: []string{}},
		{name: "no server", nodes: nil,
			state: "unavailable", reason: "noServer", servedBy: []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			st := describeLiveTVPlacement(test.nodes, test.selected, now)
			if st.State != test.state || st.Reason != test.reason || !slices.Equal(st.ServedBy, test.servedBy) || st.Sessions != test.sessions {
				t.Fatalf("got state %q reason %q served by %v sessions %d", st.State, st.Reason, st.ServedBy, st.Sessions)
			}
			if st.Available != (test.state == "dedicated") {
				t.Fatalf("available = %t", st.Available)
			}
			if test.selected != "" && test.reason != "missing" && st.HeartbeatAgeMS == nil {
				t.Fatal("no heartbeat age for the chosen node")
			}
		})
	}
}
