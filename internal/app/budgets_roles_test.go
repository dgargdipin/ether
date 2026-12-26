package app

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func TestLiveBudgetMembersFiltersByRole(t *testing.T) {
	self := cluster.Node{
		ID:   "full",
		Live: true,
		Caps: cluster.Caps{Weight: 2},
	}
	nodes := []cluster.Node{
		{ID: "src", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleSource}, Weight: 2}},
		{ID: "srv", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleServer}, Weight: 1}},
		{ID: "tx", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleTranscode}, Weight: 4}},
		{ID: "del", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleDelivery}, Weight: 4}},
		{ID: "dead-src", Live: false, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleSource}, Weight: 1}},
	}

	m := liveBudgetMembers(nodes, self)
	if len(m.weights) != 2 || m.weights["full"] != 2 || m.weights["src"] != 2 {
		t.Fatalf("source weights = %v, want only full=2 and src=2", m.weights)
	}
	if len(m.serverWeights) != 2 || m.serverWeights["full"] != 2 || m.serverWeights["srv"] != 1 {
		t.Fatalf("server weights = %v, want only full=2 and srv=1", m.serverWeights)
	}

	// Adding another RoleServer changes the cache key even though source weights are unchanged.
	withExtraServer := liveBudgetMembers(append(nodes, cluster.Node{
		ID: "srv2", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleServer}, Weight: 1},
	}), self)
	if withExtraServer.key() == m.key() {
		t.Fatalf("budget key did not change when a RoleServer peer joined: %q", m.key())
	}
}

func TestApplyBudgetsRoleAwareDivision(t *testing.T) {
	// Source specialist shares Usenet and Debrid only with other RoleSource / FullServer nodes;
	// transcode, delivery, and server-only specialists must not dilute provider budgets.
	srcSelf := cluster.Node{ID: "src-1", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleSource}, Weight: 1}}
	clusterNodes := []cluster.Node{
		{ID: "full-1", Live: true, Caps: cluster.Caps{Weight: 1}},
		{ID: "tx-1", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleTranscode}, Weight: 1}},
		{ID: "del-1", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleDelivery}, Weight: 1}},
		{ID: "srv-1", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleServer}, Weight: 1}},
	}

	srcApp := &App{
		fetcher: testFetcher(t, 20),
		debrid:  testDebrid(),
		log:     quietLog(),
	}
	srcApp.applyBudgets(liveBudgetMembers(clusterNodes, srcSelf))
	if got := srcApp.fetcher.MaxConnections(); got != 10 {
		t.Fatalf("RoleSource fetcher connections = %d, want 10 (divided across 2 source-capable nodes, not 5)", got)
	}
	st := srcApp.debrid.Stats()[0]
	if st.Slots != st.AccountSlots/2 {
		t.Fatalf("RoleSource debrid slots = %d, want %d (account %d / 2)", st.Slots, st.AccountSlots/2, st.AccountSlots)
	}

	// Server specialist has nil fetcher and nil debrid, and divides TMDB only
	// across RoleServer / FullServer nodes (ignoring source/transcode/delivery).
	srvSelf := cluster.Node{ID: "srv-1", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleServer}, Weight: 1}}
	srvClusterNodes := []cluster.Node{
		{ID: "full-1", Live: true, Caps: cluster.Caps{Weight: 1}},
		{ID: "src-1", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleSource}, Weight: 1}},
		{ID: "tx-1", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleTranscode}, Weight: 1}},
		{ID: "del-1", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleDelivery}, Weight: 1}},
	}

	srvApp := &App{
		tmdb: tmdb.New("k", quietLog()),
		log:  quietLog(),
	}
	defer srvApp.tmdb.Close()
	srvApp.applyBudgets(liveBudgetMembers(srvClusterNodes, srvSelf))
	if rate, _ := srvApp.tmdb.RateLimit(); rate != 20 {
		t.Fatalf("RoleServer TMDB rate = %v, want 20 (40/2 server-capable nodes, not 40/5)", rate)
	}
}

func TestRunBudgetsRoleServerWithoutFetcher(t *testing.T) {
	solo := cluster.NewSolo(cluster.Local{
		Identity: cluster.Identity{NodeID: "srv-1", Name: "srv-1"},
		Roles:    config.NodeRoles{config.RoleServer},
	}, nil)
	fm := &liveMembers{fakeMembers: fakeMembers{Solo: solo}}
	self := cluster.Node{ID: "srv-1", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleServer}}}
	txPeer := cluster.Node{ID: "tx-1", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleTranscode}}}
	fm.set(self, txPeer)

	a := &App{
		cluster: fm,
		tmdb:    tmdb.New("k", quietLog()),
		log:     quietLog(),
	}
	defer a.tmdb.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.runBudgets(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	// Only srv-1 has RoleServer, so TMDB keeps full 40/s even with a transcode peer live.
	waitUntil(t, "RoleServer keeps full TMDB rate with transcode peer", func() bool {
		rate, _ := a.tmdb.RateLimit()
		return rate == 40
	})

	// Joining a second RoleServer halves TMDB to 20/s.
	srvPeer := cluster.Node{ID: "srv-2", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleServer}}}
	fm.set(self, txPeer, srvPeer)
	_ = fm.Publish(ctx, cluster.TopicMembers, []byte("srv-2"))
	waitUntil(t, "RoleServer halves TMDB rate when second RoleServer joins", func() bool {
		rate, _ := a.tmdb.RateLimit()
		return rate == 20
	})
}
