package runner

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// A verified usable item of a live job, settled by reconciliation without
// a publication, is left for the job to adopt. In the leader's turn
// reconciliation runs before the job walk; if it wrote the job's wait and
// the row's next reading to the same instant, every later reconciliation
// would run first and postpone the job again, forever. The model here runs
// that order for two hours of one-minute turns, for two jobs of two titles,
// with a step that never adopts (it waits six hours): each job must run in
// the same turn as every reconciliation that hands it the item, and only
// then. Leadership moves to another node after 40 turns (the former leader
// can then settle, defer or run nothing) and the new leader restarts after
// 80 (a new store over the same database).
func TestReconcileBeforeWalk(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	clock := &fakeClock{at: epoch}
	base := keep.NewStore(db, clock.now)
	base.SetDatabaseClock(clock.database)
	must(db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,1,'a',0)`))
	term := func(st *keep.Store, node string, ep int64) worker {
		return worker{store: st.AsLeader(node, ep), node: node, epoch: ep}
	}
	w := term(base, "a", 1)
	var jobs []keep.Job
	var rows []keep.Dispatch
	for n := int64(60); n < 62; n++ {
		j, d := claimedAdd(t, w.store, w, n)
		// The owner's add answered nothing it could use: the row waits for
		// its reading and the job waits with it.
		uncertain := Result{Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptUncertain}}}
		check(t, w.run(ctx, j, stepFunc(func(context.Context, keep.Job) Result { return uncertain }), nil, nil))
		jobs, rows = append(jobs, j), append(rows, d)
	}
	runs := map[int64]int{}
	step := stepFunc(func(_ context.Context, j keep.Job) Result { runs[j.ID]++; return Result{Verdict: AwaitingAdd} })
	turn := func(w worker) (map[int64]bool, error) {
		adopted := map[int64]bool{}
		// Reconciliation: every due row, read as usable, no publication.
		due, _, err := w.store.DueDispatches(ctx, keep.DueCursor{}, 64)
		if err != nil {
			return nil, err
		}
		for _, row := range due {
			now := must(w.store.DatabaseTime(ctx))
			in := keep.Settlement{DispatchID: row.ID, Reading: keep.Reading{State: keep.ReadComplete, At: now, Item: keep.ItemUsable, ItemID: "T1"},
				SentBy: row.AuthorizedAt.Add(keep.DispatchSendBound)}
			out, err := w.store.SettleDispatch(ctx, keep.Settler{Node: w.node}, in, Continuation(Result{}))
			if err != nil {
				return adopted, err
			}
			adopted[row.JobID] = adopted[row.JobID] || out.Adopt
		}
		// Then the job walk.
		_, _, _, err = w.pass(ctx, clock.now, func() Step { return step })
		return adopted, err
	}
	// Both jobs started at epoch. Each observation uses zero jitter.
	next := epoch.Add(keep.DispatchSendBound + keep.DispatchReadAfter)
	for i := range 120 {
		clock.add(time.Minute)
		switch i {
		case 40:
			must(db.ExecContext(ctx, `UPDATE cluster_leader SET epoch=2,node_id='b' WHERE id=1`))
			if _, err := w.store.SettleDispatch(ctx, keep.Settler{Node: "a"}, keep.Settlement{DispatchID: rows[0].ID}, Continuation(Result{})); !errors.Is(err, keep.ErrNotLeader) {
				t.Fatalf("the former leader settled: %v", err)
			}
			if _, err := w.store.DeferDispatch(ctx, keep.Settler{Node: "a"}, rows[0].ID, 0); !errors.Is(err, keep.ErrNotLeader) {
				t.Fatalf("the former leader deferred: %v", err)
			}
			// A job made due for this check only: the former leader must
			// not run it.
			var due, wait int64
			check(t, db.QueryRowContext(ctx, `SELECT due_at,wait_until FROM keep_jobs WHERE id=?`, jobs[0].ID).Scan(&due, &wait))
			must(db.ExecContext(ctx, `UPDATE keep_jobs SET due_at=0,wait_until=0 WHERE id=?`, jobs[0].ID))
			before := maps.Clone(runs)
			_, _, _, _ = w.pass(ctx, clock.now, func() Step { return step })
			if !maps.Equal(runs, before) {
				t.Fatal("the former leader ran a job")
			}
			must(db.ExecContext(ctx, `UPDATE keep_jobs SET due_at=?,wait_until=? WHERE id=?`, due, wait, jobs[0].ID))
			w = term(base, "b", 2)
		case 80:
			base = keep.NewStore(db, clock.now)
			base.SetDatabaseClock(clock.database)
			w = term(base, "b", 2)
		}
		before := maps.Clone(runs)
		adopted, err := turn(w)
		check(t, err)
		now := clock.now()
		due := !now.Before(next)
		for _, j := range jobs {
			ran := runs[j.ID] > before[j.ID]
			if adopted[j.ID] != ran {
				t.Fatalf("turn %d, job %d: item handed over %v, job ran %v", i, j.ID, adopted[j.ID], ran)
			}
			if ran != due {
				t.Fatalf("turn %d, job %d ran %v, next handoff %v", i, j.ID, ran, next)
			}
		}
		if due {
			next = now.Add(keep.FollowDelay(now.Sub(epoch), 0))
		}
	}
	for k, j := range jobs {
		if open, _, charged := dispatchRow(t, db, rows[k].ID); !open || !charged || must(base.Job(ctx, j.ID)).Adds != 1 {
			t.Fatalf("job %d: open=%v charged=%v adds=%d", j.ID, open, charged, must(base.Job(ctx, j.ID)).Adds)
		}
	}
}
