package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSourceRoleConstructionBoundary(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	db := store.OpenTest(t)
	a := &App{opts: Options{DataDir: dir}, cfg: cfg, db: db, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := a.buildCluster(store.SQLite); err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	// Construction resolves an executable without starting it. Media/process
	// acceptance belongs to the source-prober invariants and shipping lab.
	probePath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sourceCfg := cfg.Read()
	sourceCfg.Transcode.FFprobePath = probePath
	if err := a.buildSourceRole(ctx, sourceCfg); err != nil {
		t.Fatal(err)
	}
	if a.sourceProber == nil || a.playback == nil || a.resolver == nil || a.fetcher == nil || a.cache == nil || a.users == nil || a.safety == nil {
		t.Fatal("source dependencies missing")
	}
	if err := cfg.Update(func(c *config.Config) error { c.Cache.BudgetBytes = 1234567; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, budget := a.cache.Usage(); budget != 1234567 {
		t.Fatal("source-owned configuration did not apply")
	}
	if a.transcoder != nil || a.frontends != nil || a.registrar != nil || a.gdm != nil || a.personalize != nil || a.handler != nil {
		t.Fatal("source constructed an unrelated role service")
	}
}

// clusteredMembership reports a shared-database cluster and records the
// topics components subscribe to.
type clusteredMembership struct {
	cluster.Cluster
	mu     sync.Mutex
	topics map[string]bool
}

func (*clusteredMembership) Mode() string { return cluster.ModePostgres }

func (c *clusteredMembership) Subscribe(topic string, fn func([]byte)) func() {
	c.mu.Lock()
	c.topics[topic] = true
	c.mu.Unlock()
	return c.Cluster.Subscribe(topic, fn)
}

func (c *clusteredMembership) subscribed(topic string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.topics[topic]
}

// A source node plays debrid releases itself, so it adds and removes
// torrents on the shared accounts: it must take part in the cluster's add
// claims, removal checks and streaming leases like a full server.
func TestSourceRoleJoinsTheDebridCluster(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	db := store.OpenTest(t)
	a := &App{opts: Options{DataDir: dir}, cfg: cfg, db: db, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := a.buildCluster(store.SQLite); err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	membership := &clusteredMembership{Cluster: a.cluster, topics: map[string]bool{}}
	a.cluster = membership
	a.dbAvail = store.NewAvailability(nil)
	probePath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sourceCfg := cfg.Read()
	sourceCfg.Transcode.FFprobePath = probePath
	if err := a.buildSourceRole(ctx, sourceCfg); err != nil {
		t.Fatal(err)
	}
	if !membership.subscribed(debrid.TopicBackoff) {
		t.Fatal("source node's debrid service is not connected to the cluster")
	}
	// When the database answers again after an outage, the node renews its
	// streaming leases at once instead of on the next tick; the renewal also
	// drops a lease on a torrent it no longer streams.
	self := a.cluster.Self().ID
	if _, err := db.ExecContext(ctx, `INSERT INTO debrid_leases (provider_id, torrent_id, node_id, expires_at) VALUES ('rd', 'gone', ?, ?)`, self, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	leases := func() int {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM debrid_leases WHERE node_id = ?`, self).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	a.dbAvail.Fail(errors.New("connection refused"))
	a.dbAvail.OK()
	deadline := time.Now().Add(5 * time.Second)
	for leases() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("streaming leases were not renewed when the database came back")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Closing the node stops following the database: a later recovery must
	// not reach the closed debrid engine.
	a.Close()
	a.dbAvail.Fail(errors.New("connection refused"))
	a.dbAvail.OK()
}
