package playback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

// twoNodes builds two Managers sharing one database (on PostgreSQL: one
// schema) and an in-memory cluster bus, as two cluster nodes would.
func twoNodes(t *testing.T, tweak func(h *harness, o *Options)) (*harness, *harness, *clusterbus.Hub) {
	t.Helper()
	db := store.OpenTest(t)
	hub := clusterbus.NewHub()
	rels := []*fakeRelease{mkv("A", 10000, time.Minute)}
	mk := func(name string) *harness {
		return newHarness(t, rels, []string{"A"}, func(h *harness, o *Options) {
			h.db, h.node = db, hub.Node(name)
			o.SessionHeartbeat = 50 * time.Millisecond
			if tweak != nil {
				tweak(h, o)
			}
		})
	}
	return mk("a"), mk("b"), hub
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestClusterUserLimitSpansNodes(t *testing.T) {
	a, b, _ := twoNodes(t, func(h *harness, o *Options) { h.cfg.Server.DefaultStreamLimit = 1 })
	ctx := context.Background()
	ps := a.prepare(friend, movieKey, "tv")
	if _, err := b.m.Prepare(ctx, friend, movie2, defaultCaps("phone")); !errors.Is(err, core.ErrStreamLimit) {
		t.Fatalf("second stream on another node admitted: %v", err)
	}
	// Other users are unaffected (no server limit).
	b.prepare(owner, movie2, "owner-tv")
	// The same client moving to the other node replaces its stream.
	moved := b.prepare(friend, movie3, "tv")
	b.m.Stop(moved.ID)
	a.m.Stop(ps.ID)
	eventually(t, "slot freed cluster-wide", func() bool {
		_, err := b.m.Prepare(ctx, friend, movie2, defaultCaps("phone"))
		return err == nil
	})
}

func TestClusterPreparedSourceVisibilityTracksOpen(t *testing.T) {
	a, b, _ := twoNodes(t, nil)
	caps := defaultCaps("device")
	caps.Protocol = "jellyfin"
	source, err := a.m.PrepareSurface(context.Background(), friend, movieKey, caps, "", false)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "remote prepared marker", func() bool {
		for _, s := range b.m.RemoteSessions(context.Background()) {
			if s.ID == source.ID {
				return s.PreparedOnly
			}
		}
		return false
	})
	if !a.m.MarkSurfaceOpened(source.ID) {
		t.Fatal("failed to mark open")
	}
	eventually(t, "remote opened marker", func() bool {
		for _, s := range b.m.RemoteSessions(context.Background()) {
			if s.ID == source.ID {
				return !s.PreparedOnly
			}
		}
		return false
	})
	a.m.Stop(source.ID)
}

func TestClusterPreparedSnapshotMixedVersions(t *testing.T) {
	// Old readers ignore the additive marker; new readers treat a missing
	// marker from old nodes as an opened legacy playback.
	type oldSession struct {
		ID       string
		UserID   int64
		ClientID string
		Key      core.RatingKey
	}
	newSnapshot := sharedSnapshot(&core.PlaySession{ID: "new", UserID: 7, ClientID: "device", Key: movieKey, PreparedOnly: true})
	var old oldSession
	if err := json.Unmarshal([]byte(newSnapshot), &old); err != nil || old.ID != "new" || old.UserID != 7 || old.Key != movieKey {
		t.Fatalf("old reader: %+v %v", old, err)
	}
	oldSnapshot, err := json.Marshal(oldSession{ID: "old", UserID: 7, ClientID: "device", Key: movieKey})
	if err != nil {
		t.Fatal(err)
	}
	var current core.PlaySession
	if err := json.Unmarshal(oldSnapshot, &current); err != nil || current.ID != "old" || current.PreparedOnly {
		t.Fatalf("new reader: %+v %v", current, err)
	}
}

func TestClusterCollidingPlexAndBrokerScopesConsumeSeparateSlots(t *testing.T) {
	for _, brokerFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("brokerFirst=%t", brokerFirst), func(t *testing.T) {
			a, b, _ := twoNodes(t, func(h *harness, _ *Options) { h.cfg.Server.MaxStreams = 1 })
			ctx := context.Background()
			caps := defaultCaps("8:jellyfincolliding-device")
			caps.Protocol = "plex"
			caps.AwaitAdmissionIndex = true
			caps.DeferSourceCodecValidation = true
			other := caps
			other.Protocol = "jellyfin"
			var first *core.PlaySession
			var err error
			if brokerFirst {
				first, err = a.m.PrepareSurface(ctx, friend, movieKey, other, "", false)
			} else {
				first, err = a.m.Prepare(ctx, friend, movieKey, caps)
			}
			if err != nil {
				t.Fatal(err)
			}
			if brokerFirst {
				_, err = b.m.Prepare(ctx, friend, movieKey, caps)
			} else {
				_, err = b.m.PrepareSurface(ctx, friend, movieKey, other, "", false)
			}
			if !errors.Is(err, core.ErrStreamLimit) {
				t.Fatalf("remote collision bypassed stream limit: %v", err)
			}
			a.m.Stop(first.ID)
		})
	}
}

func TestClusterServerLimitAndLiveTVUnits(t *testing.T) {
	a, b, _ := twoNodes(t, func(h *harness, o *Options) { h.cfg.Server.MaxStreams = 2 })
	ctx := context.Background()
	a.prepare(owner, movieKey, "tv")
	// A live TV viewing unit on node B takes the second slot...
	if err := b.m.BeginChannel(friend, defaultCaps("iptv"), "0123456789abcdef0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	// ...its programme sources do not take more...
	if _, err := b.m.PrepareChannel(ctx, friend, movie2, defaultCaps("prog"), "0123456789abcdef0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	// ...and the server is full everywhere.
	if _, err := a.m.Prepare(ctx, friend, movie3, defaultCaps("other")); !errors.Is(err, core.ErrStreamLimit) {
		t.Fatalf("server limit exceeded across nodes: %v", err)
	}
	if err := a.m.BeginChannel(owner, defaultCaps("iptv2"), "fedcba9876543210fedcba9876543210"); !errors.Is(err, core.ErrStreamLimit) {
		t.Fatalf("live TV unit admitted past the server limit: %v", err)
	}
}

func TestClusterAdmissionIsAtomic(t *testing.T) {
	a, b, _ := twoNodes(t, func(h *harness, o *Options) { h.cfg.Server.MaxStreams = 1 })
	groups := []string{
		"00000000000000000000000000000001", "00000000000000000000000000000002",
		"00000000000000000000000000000003", "00000000000000000000000000000004",
		"00000000000000000000000000000005", "00000000000000000000000000000006",
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted := 0
	for i, g := range groups {
		m := a.m
		if i%2 == 1 {
			m = b.m
		}
		wg.Add(1)
		go func(m *Manager, g string, uid int64) {
			defer wg.Done()
			if err := m.BeginChannel(&core.User{ID: uid, Username: g}, defaultCaps(g), g); err == nil {
				mu.Lock()
				admitted++
				mu.Unlock()
			}
		}(m, g, int64(10+i))
	}
	wg.Wait()
	if admitted != 1 {
		t.Fatalf("admitted %d streams with a server limit of 1", admitted)
	}
}

func TestClusterRemoteSessionsAndDeadNodes(t *testing.T) {
	a, b, hub := twoNodes(t, func(h *harness, o *Options) { h.cfg.Server.MaxStreams = 1 })
	ps := a.prepare(friend, movieKey, "tv")
	var remote []*core.PlaySession
	eventually(t, "B sees A's session", func() bool {
		remote = b.m.RemoteSessions(context.Background())
		return len(remote) == 1
	})
	if r := remote[0]; r.ID != ps.ID || r.Node != "a" || r.TitleName != "The Signal (1999)" || r.Username != "friend" || r.Source != nil {
		t.Fatalf("remote session %+v", r)
	}
	if got := a.m.RemoteSessions(context.Background()); len(got) != 0 {
		t.Fatalf("A lists its own session as remote: %v", got)
	}
	if _, err := b.m.Prepare(context.Background(), owner, movie2, defaultCaps("x")); !errors.Is(err, core.ErrStreamLimit) {
		t.Fatalf("limit not applied: %v", err)
	}
	// Node A dies: its streams stop counting as soon as the cluster sees it.
	hub.Kill("a")
	time.Sleep(liveNodesTTL + 100*time.Millisecond)
	if _, err := b.m.Prepare(context.Background(), owner, movie2, defaultCaps("x")); err != nil {
		t.Fatalf("dead node's stream still counted: %v", err)
	}
	if got := b.m.RemoteSessions(context.Background()); len(got) != 0 {
		t.Fatalf("dead node's sessions listed: %v", got)
	}
}

// Rows an old process of this node left behind are removed at startup;
// other nodes' rows are not touched.
func TestClusterStartupClearsOnlyOwnRows(t *testing.T) {
	db := store.OpenTest(t)
	ctx := context.Background()
	for _, row := range []struct{ id, node string }{{"old-a", "a"}, {"live-b", "b"}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO playback_live_sessions(id,node_id,user_id,kind,updated_at) VALUES(?,?,1,'session',?)`,
			row.id, row.node, time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	hub := clusterbus.NewHub()
	newHarness(t, nil, nil, func(h *harness, o *Options) { h.db, h.node = db, hub.Node("a") })
	var ids []string
	rows, err := db.QueryContext(ctx, `SELECT id FROM playback_live_sessions ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	if len(ids) != 1 || ids[0] != "live-b" {
		t.Fatalf("rows after startup: %v", ids)
	}
}

// A database outage never stops playback: admission fails open.
func TestClusterAdmissionFailsOpen(t *testing.T) {
	h := newHarness(t, nil, nil)
	broken := store.OpenTest(t)
	broken.Close()
	r := newRegistry(h.m, broken, clusterbus.NewHub().Node("x"))
	id := identity{userID: 1, clientID: "c", key: movieKey}
	err := r.admit(context.Background(), owner, id, unitRow{id: "p", user: 1, kind: unitPending}, 0, 0, 1, 1)
	if err != nil {
		t.Fatalf("admission failed closed: %v", err)
	}
}

// A reserved live TV channel has no session, but it is admitted playback on
// its own node and on the others; an unreadable registry is an error.
func TestClusterAdmittedCountsReservedChannels(t *testing.T) {
	a, b, _ := twoNodes(t, nil)
	ctx := context.Background()
	admitted := func(h *harness) bool {
		on, err := h.m.Admitted(ctx)
		return on && err == nil
	}
	if admitted(a) || admitted(b) {
		t.Fatal("admitted before anything plays")
	}
	group := "abcdef0123456789abcdef0123456789"
	if err := a.m.BeginChannel(owner, defaultCaps("iptv"), group); err != nil {
		t.Fatal(err)
	}
	if !admitted(a) {
		t.Fatal("a reserved channel is not admitted on its node")
	}
	eventually(t, "channel admitted on the other node", func() bool { return admitted(b) })
	a.m.EndChannel(group)
	eventually(t, "channel ended on the other node", func() bool { return !admitted(b) })
	if admitted(a) {
		t.Fatal("ended channel still admitted on its node")
	}
	broken := store.OpenTest(t)
	broken.Close()
	r := newRegistry(a.m, broken, clusterbus.NewHub().Node("x"))
	if _, err := r.admitted(ctx); err == nil {
		t.Fatal("read with a closed database did not fail")
	}
}

// Standalone managers (no Cluster) never touch the shared table.
func TestStandaloneWritesNoSessionRows(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"})
	h.prepare(owner, movieKey, "tv")
	if h.m.reg != nil || h.m.RemoteSessions(context.Background()) != nil {
		t.Fatal("standalone manager has a registry")
	}
}

// An owner change made on one node drops the warm detail-page entries of
// every node.
func TestInvalidateTitleReachesEveryNode(t *testing.T) {
	a, b, hub := twoNodes(t, nil)
	warm := func(h *harness, key core.RatingKey) {
		h.m.mu.Lock()
		h.m.warm[identity{userID: 1, clientID: "c", key: key}] = &warmEntry{}
		h.m.mu.Unlock()
	}
	count := func(h *harness) int {
		h.m.mu.Lock()
		defer h.m.mu.Unlock()
		return len(h.m.warm)
	}
	warm(a, movieKey)
	warm(b, movieKey)
	warm(b, movie2)
	if n := a.m.InvalidateTitleEverywhere(movieKey); n != 1 {
		t.Fatalf("local entries dropped %d", n)
	}
	eventually(t, "B drops the title", func() bool { return count(b) == 1 })
	b.m.mu.Lock()
	_, kept := b.m.warm[identity{userID: 1, clientID: "c", key: movie2}]
	b.m.mu.Unlock()
	if !kept {
		t.Fatal("B dropped another title")
	}
	// A bus resync drops every warm entry.
	hub.Resync("b")
	eventually(t, "resync clears", func() bool { return count(b) == 0 })
}

func TestClusterRegistryWakeKeepsCallerQueryStats(t *testing.T) {
	h := newHarness(t, nil, nil, func(_ *harness, o *Options) {
		o.SessionHeartbeat = time.Hour
	})
	db := store.OpenTest(t)
	r := newRegistry(h.m, db, clusterbus.NewHub().Node("release-test"))
	r.start()
	defer r.close()
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `INSERT INTO playback_live_sessions (id,node_id,user_id,kind,updated_at)
		VALUES (?,?,?,?,?)`, "pending-test", r.self, 1, unitPending, h.m.now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var work lifecycle.Activity
	request, queries := store.WithQueryStats(perftrace.WithBackgroundWork(ctx, &work))
	queries.TrackOpenStatements()
	idle := func() <-chan struct{} {
		r.usenetMu.Lock()
		defer r.usenetMu.Unlock()
		r.pokeContext(request)
		return work.Idle()
	}()
	if idle == nil {
		t.Fatal("registry wake did not register with its request")
	}
	select {
	case <-idle:
	case <-time.After(5 * time.Second):
		t.Fatal("registry wake did not settle")
	}
	if queries.Queries() != 2 || queries.Reads() != 1 || queries.Writes() != 1 || queries.WriteTransactions() != 1 {
		t.Fatalf("settled registry wake queries=%d reads=%d writes=%d transactions=%d",
			queries.Queries(), queries.Reads(), queries.Writes(), queries.WriteTransactions())
	}
	for _, st := range queries.Statements() {
		if st.Open != 0 {
			t.Fatalf("settled registry wake has an open statement: %s", st.SQL)
		}
	}
}

func TestClusterRegistryEmptySnapshotCleanup(t *testing.T) {
	for _, tc := range []struct {
		name       string
		owned      bool
		stalePeer  bool
		wantWrites int64
	}{
		{name: "fresh peer only"},
		{name: "owned orphan", owned: true, wantWrites: 1},
		{name: "stale peer", stalePeer: true, wantWrites: 1},
		{name: "owned orphan and stale peer", owned: true, stalePeer: true, wantWrites: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil, nil)
			db := store.OpenTest(t)
			r := newRegistry(h.m, db, clusterbus.NewHub().Node("a"))
			ctx := t.Context()
			now := h.m.now().UnixMilli()
			staleBefore := now - staleRowAge.Milliseconds()
			insert := func(id, node, kind string, updated int64) {
				t.Helper()
				if _, err := db.ExecContext(ctx, `INSERT INTO playback_live_sessions (id,node_id,user_id,kind,updated_at)
					VALUES (?,?,1,?,?)`, id, node, kind, updated); err != nil {
					t.Fatal(err)
				}
			}
			// Keep a peer row exactly at the cutoff, even when another peer row expires.
			insert("peer-at-cutoff", "b", unitSession, staleBefore)
			if tc.owned {
				insert("released-claim", r.self, unitPending, now)
			}
			if tc.stalePeer {
				insert("expired-peer", "b", unitSession, staleBefore-1)
			}

			request, stats := store.WithQueryStats(ctx)
			if err := r.sync(request); err != nil {
				t.Fatal(err)
			}
			if stats.Reads() != 1 || stats.Writes() != tc.wantWrites || stats.WriteTransactions() != tc.wantWrites {
				t.Fatalf("empty snapshot SQL = %d reads, %d writes, %d write transactions, want 1, %d, %d",
					stats.Reads(), stats.Writes(), stats.WriteTransactions(), tc.wantWrites, tc.wantWrites)
			}
			var count int
			var id string
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MIN(id), '') FROM playback_live_sessions`).
				Scan(&count, &id); err != nil {
				t.Fatal(err)
			}
			if count != 1 || id != "peer-at-cutoff" {
				t.Fatalf("registry after cleanup = %d rows, first %q, want only the peer row at the cutoff", count, id)
			}
		})
	}
}

func TestVelaPlaybackClusterShowsPausedWithoutHoldingCapacity(t *testing.T) {
	a, b, _ := twoNodes(t, func(h *harness, o *Options) { h.cfg.Server.MaxStreams = 1 })
	ctx := t.Context()
	caps := defaultCaps("vela-tv")
	caps.Protocol = "vela"
	ps, err := a.m.PrepareSurface(ctx, friend, movieKey, caps, "", false)
	if err != nil || !a.m.MarkSurfaceOpened(ps.ID) {
		t.Fatalf("open Vela playback: %v", err)
	}
	a.m.PlaybackSessionProgress(ps.ID, 10*time.Second, "playing")
	a.m.PlaybackSessionProgress(ps.ID, 15*time.Second, "paused")
	eventually(t, "peer lists the paused Vela source and playhead", func() bool {
		remote := b.m.RemoteSessions(ctx)
		return len(remote) == 1 && remote[0].ID == ps.ID && remote[0].Liveness == core.SessionLivenessPaused &&
			remote[0].ViewOffset != nil && *remote[0].ViewOffset == 15_000
	})
	if admitted, err := b.m.Admitted(ctx); admitted || err != nil {
		t.Fatalf("pause reported as a stream reservation: %t, %v", admitted, err)
	}
	if _, err := b.m.Prepare(ctx, owner, movie2, defaultCaps("other")); err != nil {
		t.Fatalf("pause occupied the cluster stream slot: %v", err)
	}
}
