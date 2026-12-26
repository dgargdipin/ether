package runner

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// pgNodes opens a fresh schema and returns a factory for started cluster
// nodes on it, each with its own pool, as separate processes would have.
func pgNodes(t *testing.T) func(name string) (*cluster.Postgres, *sql.DB) {
	t.Helper()
	raw := os.Getenv(store.TestPostgresEnv)
	if raw == "" {
		t.Skip("set " + store.TestPostgresEnv + " to run PostgreSQL cluster tests")
	}
	ctx := context.Background()
	base, err := store.OpenTestPostgres(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { base.Close() })
	var schema string
	check(t, base.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema))
	u := must(url.Parse(raw))
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return func(name string) (*cluster.Postgres, *sql.DB) {
		t.Helper()
		db := must(sql.Open(store.PostgresDriverName, u.String()))
		db.SetMaxOpenConns(4)
		p := must(cluster.NewPostgres(cluster.Options{
			DB:                db,
			Local:             cluster.Local{Identity: cluster.Identity{NodeID: name, Name: name}, Version: "test"},
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
			HeartbeatInterval: 100 * time.Millisecond, LiveAfter: 700 * time.Millisecond,
			ElectionInterval: 100 * time.Millisecond, ProbeTimeout: 2 * time.Second,
			StepDownHold: 100 * time.Millisecond, IdleSessionTimeout: 3 * time.Second,
			ListenPing: 300 * time.Millisecond, MinBackoff: 50 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
		}))
		check(t, p.Start(ctx))
		t.Cleanup(func() {
			p.Close()
			db.Close()
		})
		return p, db
	}
}

// failingSender is a node whose bus publications never leave it.
type failingSender struct{ *cluster.Postgres }

func (failingSender) Publish(context.Context, string, []byte) error {
	return errors.New("sender lost its connection")
}

// A job committed on another node reaches the idle leader even when that
// node's bus publication after the commit fails: the notification commits
// with the change. A change in a caller's transaction wakes the leader when
// it commits, and one rolled back sends nothing.
func TestWakeFromAnotherPostgresNode(t *testing.T) {
	node := pgNodes(t)
	a, dbA := node("a")
	deadline := time.Now().Add(hang)
	for !a.IsLeader() {
		if time.Now().After(deadline) {
			t.Fatal("a did not lead")
		}
		time.Sleep(20 * time.Millisecond)
	}
	b, dbB := node("b")
	// Both nodes read one test clock, not the database's.
	clock := &fakeClock{at: epoch}
	sb := keep.NewStore(dbB, nil)
	sb.SetDatabaseClock(clock.database)
	// The keeps exist before either runner starts, so no earlier Keep
	// notification can stand in for a job's own.
	first := must(sb.Add(t.Context(), keep.Keep{TitleKey: core.MovieKey(1)}, reason))
	second := must(sb.Add(t.Context(), keep.Keep{TitleKey: core.MovieKey(2)}, reason))
	var heard atomic.Int32 // Keep notifications the leader's node received
	defer a.Subscribe(Topic, func([]byte) { heard.Add(1) })()
	// The marker goes on its own topic, so it never wakes the runner.
	const markerTopic = "keep:test-marker"
	end := make(chan struct{}, 1)
	defer a.Subscribe(markerTopic, func([]byte) { end <- struct{}{} })()
	ran := make(chan int64, 16)
	slept := make(chan struct{}, 16)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	sa := keep.NewStore(dbA, nil)
	sa.SetDatabaseClock(clock.database)
	ra := Runner{Store: sa, Cluster: a, NewPass: func(*keep.Store) Step {
		return stepFunc(func(_ context.Context, j keep.Job) Result {
			ran <- j.ID
			return Result{Verdict: Matched}
		})
	}, seams: &seams{asleep: func(pending func() bool) {
		if pending() {
			return // it runs again at once
		}
		select {
		case slept <- struct{}{}:
		default:
		}
	}}}
	// The follower's notification hook must be in place before its first
	// write.
	ready := make(chan struct{})
	rb := Runner{Store: sb, Cluster: failingSender{b}, NewPass: func(*keep.Store) Step { return nil }, seams: &seams{ready: func() { close(ready) }}}
	wg.Add(2)
	go func() { defer wg.Done(); ra.Run(ctx) }()
	go func() { defer wg.Done(); rb.Run(ctx) }()
	select {
	case <-ready:
	case <-time.After(hang):
		t.Fatal("follower did not start")
	}
	select {
	case <-slept: // the leader is idle
	case <-time.After(hang):
		t.Fatal("leader did not settle")
	}
	expect := func(name string, want int64) {
		t.Helper()
		select {
		case id := <-ran:
			if id != want {
				t.Fatalf("%s: ran job %d, want %d", name, id, want)
			}
		case <-time.After(hang):
			t.Fatalf("%s: the leader never heard of a job committed on another node", name)
		}
	}
	expect("store write", must(sb.AddJob(ctx, keep.Job{KeepID: first.ID, Kind: keep.JobAdd})).ID)
	// The leader goes back to sleep with no wake pending; nothing below but
	// the caller's commit can wake it again (the marker has its own topic).
	select {
	case <-slept:
	case <-time.After(hang):
		t.Fatal("leader did not settle after the job")
	}

	tx := must(dbB.BeginTx(ctx, nil))
	must(sb.WithTx(tx).AddJob(ctx, keep.Job{KeepID: second.ID, Kind: keep.JobAdd}))
	check(t, tx.Rollback())
	// Notifications arrive in commit order: by the marker, the leader's
	// node has heard everything sent before it.
	check(t, b.Publish(ctx, markerTopic, nil))
	select {
	case <-end:
	case <-time.After(hang):
		t.Fatal("marker not delivered")
	}
	if got := heard.Load(); got != 1 {
		t.Fatalf("%d notifications for one committed job and one rolled back, want 1", got)
	}
	tx = must(dbB.BeginTx(ctx, nil))
	committed := must(sb.WithTx(tx).AddJob(ctx, keep.Job{KeepID: second.ID, Kind: keep.JobAdd}))
	check(t, tx.Commit())
	expect("caller transaction", committed.ID)
	if got := heard.Load(); got != 2 {
		t.Fatalf("%d notifications after the caller's commit, want 2", got)
	}
}
