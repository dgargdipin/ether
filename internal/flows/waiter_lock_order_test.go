package flows

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresWaiterTransitionsLockRunBeforeWaiter(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("requires PostgreSQL")
	}
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	st := openTestSQLStore(t, newFakeClock(now))
	f, err := st.SaveFlow(t.Context(), Flow{Name: "Lock order", Graph: Graph{SchemaVersion: SchemaVersion}})
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"match", "outbox match", "expire"} {
		t.Run(operation, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			run := Run{ID: NewRunID(), FlowID: f.ID, Status: RunWaiting}
			if err := st.CreateRun(ctx, run); err != nil {
				t.Fatal(err)
			}
			w := Waiter{
				ID: NewWaiterID(), RunID: run.ID, FlowID: f.ID, NodeID: "wait",
				EventType: "fixture.event", Status: "waiting", TimeoutAt: now.Add(time.Minute),
			}
			if operation == "expire" {
				w.TimeoutAt = now.Add(-time.Second)
			}
			if err := st.CreateWaiter(ctx, w); err != nil {
				t.Fatal(err)
			}
			// Hold CancelRun's first row lock until the contender reaches it.
			tx, err := st.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var pid int
			if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM flows_runs WHERE id=? FOR UPDATE`, run.ID).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			type result struct {
				changed int
				err     error
			}
			finished := make(chan result, 1)
			go func() {
				match := WaiterMatchCommit{WaiterID: w.ID, RunID: run.ID, NodeID: w.NodeID}
				switch operation {
				case "match":
					matched, err := st.ResolveWaiterAndWakeRun(ctx, match, now)
					finished <- result{store.BoolInt(matched), err}
				case "outbox match":
					_, matched, err := st.CommitOutboxEvent(ctx, 0, now, nil, []WaiterMatchCommit{match})
					finished <- result{matched, err}
				case "expire":
					expired, err := st.ExpireWaiters(ctx, now, 1)
					finished <- result{len(expired), err}
				}
			}()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				var blocked bool
				if err := st.db.QueryRowContext(ctx, `SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity WHERE CAST(? AS INTEGER) = ANY(pg_blocking_pids(pid))
				)`, pid).Scan(&blocked); err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case done := <-finished:
					t.Fatalf("contender returned before waiting for the run lock: %+v", done)
				case <-ticker.C:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			var one int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM flows_waiters WHERE id=? FOR UPDATE NOWAIT`, w.ID).Scan(&one); err != nil {
				t.Fatalf("contender already locked the waiter while waiting for the run: %v", err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE flows_runs SET status='cancelled' WHERE id=?`, run.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE flows_waiters SET status='cancelled' WHERE id=?`, w.ID); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			select {
			case done := <-finished:
				if done.err != nil || done.changed != 0 {
					t.Fatalf("contender won after cancellation: %+v", done)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var runStatus, waiterStatus string
			if err := st.db.QueryRowContext(ctx, `SELECT r.status, w.status FROM flows_runs r
				JOIN flows_waiters w ON w.run_id=r.id WHERE r.id=? AND w.id=?`, run.ID, w.ID).Scan(&runStatus, &waiterStatus); err != nil {
				t.Fatal(err)
			}
			if runStatus != "cancelled" || waiterStatus != "cancelled" {
				t.Errorf("run=%s, waiter=%s, want both cancelled", runStatus, waiterStatus)
			}
		})
	}
}
