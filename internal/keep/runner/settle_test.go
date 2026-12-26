package runner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

const settleHash = "0123456789abcdef0123456789abcdef01234567"

// claimedAdd is a job of title n claimed by node "a", with an open
// dispatch authorized at the clock's time.
func claimedAdd(t *testing.T, s *keep.Store, w worker, n int64) (keep.Job, keep.Dispatch) {
	t.Helper()
	ctx := t.Context()
	k := must(s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(n)}, reason))
	j := must(w.advance(ctx, must(s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})), claim, Result{}))
	d := must(s.BeginDispatch(ctx, keep.Dispatch{JobID: j.ID, KeepID: j.KeepID, TitleKey: j.TitleKey, Node: "a",
		ProviderID: "rd-1", ProviderKind: "realdebrid", AccountFP: fmt.Sprintf("acct-%d", n), CredentialFP: "cred", ContentKey: settleHash,
		ReleaseID: "rel", Purpose: "keep-new", ClaimID: fmt.Sprintf("claim-%d", n), InstallID: "install-1"}))
	return j, d
}

func dispatchRow(t *testing.T, db *sql.DB, id string) (open bool, readAt int64, charged bool) {
	t.Helper()
	err := db.QueryRowContext(t.Context(), `SELECT read_at,charged FROM keep_dispatches WHERE dispatch_id=?`, id).Scan(&readAt, &charged)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, false
	}
	check(t, err)
	return true, readAt, charged
}

// A step that returns a settlement has it applied by the runner with the
// job's continuation in one write: the job's revision moves by exactly one,
// an open row's job is due exactly at the row's reading, a closed row's
// job continues at once, a bind ends the job, and a release (nothing sent)
// keeps the step's own verdict.
func TestSettleInline(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := testStore(db)
	w := worker{store: s, node: "a"}
	pub := func(d keep.Dispatch) *keep.Publication {
		return &keep.Publication{Hold: keep.Hold{Protocol: core.ProtocolTorrent, ContentKey: d.ContentKey},
			Route: keep.Route{ItemID: "T1", Status: keep.RoutePresent}, Binding: keep.Binding{BoundBy: keep.BoundByAdd}}
	}
	for i, tc := range []struct {
		name   string
		result func(d keep.Dispatch) Result
		open   bool
		status keep.JobStatus
		out    keep.JobOutcome
		reason string
		adds   int
		dueNow bool
	}{
		{"follow", func(d keep.Dispatch) Result {
			return Result{Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptPending, ItemID: "T1"}}}
		}, true, keep.JobParked, keep.JobDownloading, "", 1, false},
		{"wait for the reading", func(d keep.Dispatch) Result {
			return Result{Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptUncertain}}}
		}, true, keep.JobParked, keep.JobWaiting, "", 0, false},
		{"unreadable account", func(d keep.Dispatch) Result {
			return Result{Settle: &keep.Settlement{DispatchID: d.ID, Reading: keep.Reading{State: keep.ReadFailed, At: epoch}}}
		}, true, keep.JobParked, keep.JobWaiting, keep.ReasonAccountUnreadable, 0, false},
		{"refused", func(d keep.Dispatch) Result {
			return Result{Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptRejected}}}
		}, false, keep.JobParked, keep.JobWaiting, "", 1, true},
		{"bind", func(d keep.Dispatch) Result {
			return Result{Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptReady, ItemID: "T1"}, Publication: pub(d)}}
		}, false, keep.JobDone, keep.JobNone, "", 1, false},
		{"release keeps the step's verdict", func(d keep.Dispatch) Result {
			return Result{Err: core.ErrWaitingForSlot, Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptUnsent}}}
		}, false, keep.JobParked, keep.JobWaiting, keep.ReasonWaitingForSlot, 0, false},
	} {
		j, d := claimedAdd(t, s, w, int64(10+i))
		r := tc.result(d)
		check(t, w.run(ctx, j, stepFunc(func(context.Context, keep.Job) Result { return r }), nil, nil))
		got := must(s.Job(ctx, j.ID))
		open, readAt, _ := dispatchRow(t, db, d.ID)
		switch {
		case got.Revision != j.Revision+1:
			t.Errorf("%s: revision %d after %d: not one write", tc.name, got.Revision, j.Revision)
		case open != tc.open || got.Status != tc.status || got.Outcome != tc.out || got.Reason != tc.reason || got.Adds != tc.adds:
			t.Errorf("%s: open=%v job %+v", tc.name, open, got)
		case open && got.WaitUntil.UnixMilli() != readAt:
			t.Errorf("%s: job due at %v, not at the row's reading %v", tc.name, got.WaitUntil.UnixMilli(), readAt)
		case tc.dueNow && got.WaitUntil.After(epoch):
			t.Errorf("%s: closed, but the job waits until %v", tc.name, got.WaitUntil)
		}
	}
}

// A settlement the store refuses (here: the settings changed during the
// step) changes no row; the runner then ends the job as it does after a
// refused publication.
func TestSettleInlineRefused(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := testStore(db)
	w := worker{store: s, node: "a"}
	j, d := claimedAdd(t, s, w, 30)
	step := stepFunc(func(context.Context, keep.Job) Result {
		must(s.Update(ctx, must(s.Get(ctx, j.KeepID))))
		return Result{Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptRejected}}}
	})
	err := w.run(ctx, j, step, nil, nil)
	if open, _, charged := dispatchRow(t, db, d.ID); !open || charged || must(s.Job(ctx, j.ID)).Adds != 0 {
		t.Fatalf("open=%v charged=%v err=%v", open, charged, err)
	}
	if got := must(s.Job(ctx, j.ID)); got.Status != keep.JobCancelled {
		t.Fatal(got)
	}
}

// Reconciliation gives a waiting job the same continuation as its owner
// would: the resume point it stored stays, and a closed row makes it due.
func TestSettleContinuation(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	clock := &fakeClock{at: epoch}
	s := keep.NewStore(db, nil)
	s.SetDatabaseClock(clock.database)
	w := worker{store: s, node: "a"}
	j, d := claimedAdd(t, s, w, 40)
	r := Result{ResumeRelease: "cursor", Verdict: AwaitingAdd, Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptUncertain}}}
	check(t, w.run(ctx, j, stepFunc(func(context.Context, keep.Job) Result { return r }), nil, nil))
	parked := must(s.Job(ctx, j.ID))
	clock.add(2 * time.Minute)
	in := keep.Settlement{DispatchID: d.ID, Reading: keep.Reading{State: keep.ReadComplete, At: epoch.Add(2 * time.Minute)}}
	must(s.SettleDispatch(ctx, keep.Settler{Node: "a"}, in, Continuation(Result{})))
	got := must(s.Job(ctx, j.ID))
	if open, _, _ := dispatchRow(t, db, d.ID); open || got.Adds != 1 || got.ResumeRelease != parked.ResumeRelease || parked.ResumeRelease != "cursor" ||
		got.Status != keep.JobParked || got.WaitUntil.After(clock.at) || got.Revision != parked.Revision+1 {
		t.Fatalf("open=%v parked %+v\ngot %+v", open, parked, got)
	}
}

// A settlement the store refuses while the owner's lease is live (here: the
// publication verified another item) changes no row; the runner retries the
// job under that lease, as after a refused publication.
func TestSettleInlineRefusedLive(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := testStore(db)
	w := worker{store: s, node: "a"}
	j, d := claimedAdd(t, s, w, 31)
	pub := &keep.Publication{Hold: keep.Hold{Protocol: core.ProtocolTorrent, ContentKey: d.ContentKey},
		Route: keep.Route{ItemID: "T2", Status: keep.RoutePresent}, Binding: keep.Binding{BoundBy: keep.BoundByAdd}}
	r := Result{Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptReady, ItemID: "T1"}, Publication: pub}}
	check(t, w.run(ctx, j, stepFunc(func(context.Context, keep.Job) Result { return r }), nil, nil))
	got := must(s.Job(ctx, j.ID))
	if open, _, charged := dispatchRow(t, db, d.ID); !open || charged || got.Adds != 0 || got.Status != keep.JobParked || got.Revision != j.Revision+1 {
		t.Fatalf("open=%v charged=%v job %+v", open, charged, got)
	}
}

// Reconciliation continues a recovered (queued) job as its owner would: a
// closed row makes it due at once with the charge counted.
func TestSettleReconcileQueued(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	clock := &fakeClock{at: epoch}
	s := keep.NewStore(db, nil)
	s.SetDatabaseClock(clock.database)
	w := worker{store: s, node: "a"}
	j, d := claimedAdd(t, s, w, 41)
	clock.add(10 * time.Minute)
	if n := must(s.RequeueExpired(ctx)); n != 1 {
		t.Fatalf("requeued %d", n)
	}
	queued := must(s.Job(ctx, j.ID))
	in := keep.Settlement{DispatchID: d.ID, Reading: keep.Reading{State: keep.ReadComplete, At: clock.at}}
	must(s.SettleDispatch(ctx, keep.Settler{Node: "a"}, in, Continuation(Result{})))
	got := must(s.Job(ctx, j.ID))
	if open, _, _ := dispatchRow(t, db, d.ID); open || queued.Status != keep.JobQueued || got.Status != keep.JobParked || got.Adds != 1 || got.WaitUntil.After(clock.at) {
		t.Fatalf("open=%v queued %+v\ngot %+v", open, queued, got)
	}
}

// Reconciliation keeps what no search changed: an unreadable account keeps
// the job waiting for the account with its waiting streak, and the search
// coverage the job stored stays.
func TestSettleReconcileKeepsJobState(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	clock := &fakeClock{at: epoch}
	s := keep.NewStore(db, nil)
	s.SetDatabaseClock(clock.database)
	w := worker{store: s, node: "a"}
	j, d := claimedAdd(t, s, w, 42)
	r := Result{Coverage: core.KeepCoverageSourceLimit, Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptPending, ItemID: "T1"}}}
	check(t, w.run(ctx, j, stepFunc(func(context.Context, keep.Job) Result { return r }), nil, nil))
	if got := must(s.Job(ctx, j.ID)); got.Coverage != core.KeepCoverageSourceLimit {
		t.Fatalf("fixture: %+v", got)
	}
	var since time.Time
	for i, state := range []keep.ReadState{keep.ReadFailed, keep.ReadPartial} {
		clock.add(6 * time.Minute)
		in := keep.Settlement{DispatchID: d.ID, Reading: keep.Reading{State: state, At: clock.at}}
		must(s.SettleDispatch(ctx, keep.Settler{Node: "a"}, in, Continuation(Result{})))
		got := must(s.Job(ctx, j.ID))
		if i == 0 {
			since = got.WaitingSince
		}
		if got.Reason != keep.ReasonAccountUnreadable || !got.WaitingSince.Equal(since) || got.Coverage != core.KeepCoverageSourceLimit {
			t.Errorf("reading %v: %+v", state, got)
		}
	}
	clock.add(6 * time.Minute)
	in := keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptPending, ItemID: "T1"}}
	must(s.SettleDispatch(ctx, keep.Settler{Node: "a"}, in, Continuation(Result{})))
	if got := must(s.Job(ctx, j.ID)); got.Outcome != keep.JobDownloading || got.Coverage != core.KeepCoverageSourceLimit {
		t.Errorf("follow by reconciliation: %+v", got)
	}
}

// The job's next run is the row's stored read_at, also when the database
// clock moves between the settlement's reading of it and the job's write
// (here every read of the clock advances it 2 ms; an early reading settles
// one millisecond after the settlement's time).
func TestSettleOneDeadline(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	clock := &fakeClock{at: epoch}
	s := keep.NewStore(db, nil)
	s.SetDatabaseClock(clock.database)
	w := worker{store: s, node: "a"}
	j, d := claimedAdd(t, s, w, 43)
	clock.add(70 * time.Second) // past the 60 s point, inside the lease
	s.SetDatabaseClock(func(ctx context.Context) (time.Time, error) {
		clock.add(2 * time.Millisecond)
		return clock.database(ctx)
	})
	r := Result{Settle: &keep.Settlement{DispatchID: d.ID, Reading: keep.Reading{State: keep.ReadComplete, At: epoch, Item: keep.ItemAbsent}}}
	check(t, w.run(ctx, j, stepFunc(func(context.Context, keep.Job) Result { return r }), nil, nil))
	got := must(s.Job(ctx, j.ID))
	if open, readAt, _ := dispatchRow(t, db, d.ID); !open || got.WaitUntil.UnixMilli() != readAt {
		t.Fatalf("open=%v: job due %d, row read at %d", open, got.WaitUntil.UnixMilli(), readAt)
	}
}
