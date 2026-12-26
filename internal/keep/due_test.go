package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// wantDue restates the claim rule independently of dueAt: a queued job is
// due at its retry deadline, a waiting job when both its retry and wait
// deadlines have passed, unless it is parked with no deadline; nothing else
// is due.
func wantDue(status, park string, retry, wait int64) sql.NullInt64 {
	switch {
	case status == "queued":
		return sql.NullInt64{Int64: retry, Valid: true}
	case status == "waiting" && park == "":
		return sql.NullInt64{Int64: max(retry, wait), Valid: true}
	}
	return sql.NullInt64{}
}

// checkDue asserts due_at on every job row against wantDue, and that only a
// passive wait carries a park class.
func checkDue(t *testing.T, db *sql.DB, step string) {
	t.Helper()
	rows := must(db.QueryContext(t.Context(), `SELECT id,status,park,retry_at,wait_until,due_at FROM keep_jobs ORDER BY id`))
	defer rows.Close()
	for rows.Next() {
		var id, retry, wait int64
		var status, park string
		var due sql.NullInt64
		check(t, rows.Scan(&id, &status, &park, &retry, &wait, &due))
		if want := wantDue(status, park, retry, wait); due != want {
			t.Errorf("%s: job %d (%s %q retry %d wait %d) due_at %v, want %v", step, id, status, park, retry, wait, due, want)
		}
		if passive := status == "waiting" && wait >= Passive.UnixMilli(); passive != (park != "") {
			t.Errorf("%s: job %d (%s wait %d) park %q", step, id, status, wait, park)
		}
	}
	check(t, rows.Err())
}

// current reports whether j carries its title's settings and binding
// revisions, so a claim runs it instead of cancelling it.
func current(t *testing.T, s *Store, j Job) bool {
	t.Helper()
	k := must(s.Get(t.Context(), j.KeepID))
	for _, b := range must(s.Bindings(t.Context(), j.KeepID)) {
		if b.TitleKey == j.TitleKey {
			return j.KeepRevision == k.Revision && j.BindingRevision == b.Revision
		}
	}
	return false
}

// released asserts that a permanent park was released into live work.
func released(t *testing.T, s *Store, step string, j Job) {
	t.Helper()
	got := must(s.Job(t.Context(), j.ID))
	if got.Status != JobParked || got.Park != "" || !got.WaitUntil.IsZero() || !current(t, s, got) {
		t.Errorf("%s: park not released into live work: %+v", step, got)
	}
}

// cancelled asserts that a change cancelled a parked job outright.
func cancelled(t *testing.T, s *Store, step string, j Job) {
	t.Helper()
	got := must(s.Job(t.Context(), j.ID))
	if got.Status != JobCancelled || got.Park != "" {
		t.Errorf("%s: parked job not cancelled: %+v", step, got)
	}
}

// Every statement that writes a job's status or deadlines keeps due_at in
// step, the bulk recoveries and the releases included.
func TestDueAtFollowsEveryWrite(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	now := must(s.DatabaseTime(ctx))
	show := must(s.Add(ctx, Keep{TitleKey: core.ShowKey(7), Scope: ScopeShow}, owner))
	n := 0
	add := func(j Job) Job {
		n++
		j.KeepID, j.TitleKey, j.Kind = show.ID, core.EpisodeKey(7, 1, n), JobAdd
		return must(s.AddJob(ctx, j))
	}
	update := func(j Job, f func(*Job)) Job {
		f(&j)
		return must(s.UpdateJob(ctx, j))
	}
	queued := add(Job{})
	retrying := add(Job{RetryAt: now.Add(time.Hour)})
	waiting := add(Job{Status: JobParked, WaitUntil: now.Add(time.Minute), RetryAt: now.Add(time.Hour)})
	parked := add(Job{Status: JobParked, WaitUntil: Passive, Park: ParkPermanent, Reason: ReasonAccountUnreadable})
	running := add(Job{Status: JobRunning, OwnerNode: "a", LeaseUntil: clock.t.Add(time.Hour)})
	foreign := add(Job{Status: JobRunning, OwnerNode: "b", LeaseUntil: clock.t.Add(time.Hour)})
	add(Job{Status: JobDone})
	evidence := add(Job{Status: JobParked, WaitUntil: Passive, Park: ParkEvidence, Reason: ReasonPicked})
	var later Job
	checkDue(t, db, "add")

	for _, step := range []struct {
		name string
		do   func()
	}{
		{"to waiting", func() {
			queued = update(queued, func(j *Job) { j.Status, j.WaitUntil = JobParked, now.Add(time.Hour) })
		}},
		{"to queued", func() { queued = update(queued, func(j *Job) { j.Status, j.WaitUntil = JobQueued, time.Time{} }) }},
		{"to running", func() {
			retrying = update(retrying, func(j *Job) { j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "a", clock.t.Add(time.Hour) })
		}},
		{"to passive", func() {
			waiting = update(waiting, func(j *Job) { j.WaitUntil, j.RetryAt, j.Park = Passive, time.Time{}, ParkPermanent })
		}},
		{"to done", func() { update(waiting, func(j *Job) { j.Status, j.Park, j.WaitUntil = JobDone, "", time.Time{} }) }},
		{"supersede", func() { must(s.SupersedeJob(ctx, queued, JobRetry)) }},
		{"supersede a park", func() {
			p := add(Job{Status: JobParked, WaitUntil: Passive, Park: ParkPermanent})
			must(s.SupersedeJob(ctx, p, JobRetry))
		}},
		{"expired lease", func() {
			must(db.ExecContext(ctx, `UPDATE keep_jobs SET lease_until=1 WHERE id=?`, foreign.ID))
			if must(s.RequeueExpired(ctx)) != 1 {
				t.Fatal("expired lease not recovered")
			}
		}},
		{"restart", func() {
			if must(s.Requeue(ctx, "a")) != 2 {
				t.Fatal("own leases not recovered", running)
			}
		}},
		{"settings release", func() {
			must(s.Update(ctx, must(s.Get(ctx, show.ID))))
			released(t, s, "settings", parked)
			later = add(Job{Status: JobParked, WaitUntil: Passive, Park: ParkPermanent})
		}},
		{"start release", func() {
			if must(s.RequeueParked(ctx)) != 1 {
				t.Error("start released other than the one permanent park")
			}
			released(t, s, "start", later)
		}},
		{"runner progress", func() {
			j := add(Job{Status: JobRunning, OwnerNode: "b", LeaseUntil: clock.t.Add(time.Hour)})
			must(s.Advance(ctx, j, "b", 0, func(_ *Store, cur Job, at time.Time, _ bool) (Job, error) {
				cur.Status, cur.OwnerNode, cur.LeaseUntil, cur.WaitUntil = JobParked, "", time.Time{}, at.Add(time.Hour)
				return cur, nil
			}))
		}},
		{"add charged", func() {
			j := add(Job{})
			check(t, s.Publish(ctx, j, Hold{ReleaseID: "r", Name: "r", Protocol: "torrent", ContentKey: "abc"},
				Route{AccountFP: "account", ProviderID: "rd", ItemID: "r", Origin: OriginAdded, Status: RoutePresent}, Binding{BoundBy: BoundByAdd, FilePath: "r"}))
		}},
		{"closed as invalid", func() {
			j := add(Job{})
			if !must(s.CloseInvalid(ctx, j.ID, j.Revision)) {
				t.Error("not closed")
			}
		}},
	} {
		step.do()
		checkDue(t, db, step.name)
	}
	if j := must(s.Job(ctx, evidence.ID)); j.Park != ParkEvidence || !j.WaitUntil.Equal(Passive) || j.Reason != ReasonPicked {
		t.Error("an evidence wait is ended by evidence or a successor, not settings or a start", j)
	}
}

// Migration 3 fills due_at and the park class for the jobs already stored:
// every passive wait stored before it waits for evidence.
func TestDueAtBackfill(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	now := must(s.DatabaseTime(ctx))
	show := must(s.Add(ctx, Keep{TitleKey: core.ShowKey(7), Scope: ScopeShow}, owner))
	for i, j := range []Job{
		{}, {RetryAt: now.Add(time.Hour)},
		{Status: JobParked, WaitUntil: now.Add(time.Minute)},
		{Status: JobParked, WaitUntil: now.Add(time.Minute), RetryAt: now.Add(time.Hour)},
		{Status: JobParked, WaitUntil: now.Add(time.Hour), RetryAt: now.Add(time.Minute)},
		{Status: JobParked, WaitUntil: Passive, Park: ParkEvidence, Reason: ReasonUnverified},
		{Status: JobParked, WaitUntil: Passive, Park: ParkEvidence, Reason: ReasonPicked},
		{Status: JobParked, WaitUntil: Passive, Park: ParkEvidence},
		{Status: JobRunning, OwnerNode: "a", LeaseUntil: clock.t.Add(time.Hour)},
		{Status: JobDone}, {Status: JobFailed}, {Status: JobCancelled},
	} {
		j.KeepID, j.TitleKey, j.Kind = show.ID, core.EpisodeKey(7, 1, i+1), JobAdd
		must(s.AddJob(ctx, j))
	}
	for _, q := range []string{
		`DROP INDEX keep_jobs_due_at`, `DROP INDEX keep_jobs_lease`, `DROP INDEX keep_jobs_owner`, `DROP INDEX keep_jobs_parked`,
		`ALTER TABLE keep_jobs DROP COLUMN due_at`, `ALTER TABLE keep_jobs DROP COLUMN park`,
		`CREATE INDEX keep_jobs_due ON keep_jobs(status,retry_at,wait_until,id) WHERE status IN ('queued','waiting')`,
		`DELETE FROM schema_migrations WHERE component='keep' AND version=3`,
	} {
		must(db.ExecContext(ctx, q))
	}
	check(t, store.Migrate(ctx, db))
	var filled, evidence, permanent int
	check(t, db.QueryRowContext(ctx, `SELECT COUNT(due_at), SUM(CASE WHEN park='evidence' THEN 1 ELSE 0 END), SUM(CASE WHEN park='permanent' THEN 1 ELSE 0 END) FROM keep_jobs`).Scan(&filled, &evidence, &permanent))
	// Before migration 3 only evidence waits were passive: the runner
	// parked nothing for good.
	if filled != 5 || evidence != 3 || permanent != 0 {
		t.Fatalf("%d jobs due, %d evidence and %d permanent parks; want 5, 3 and 0", filled, evidence, permanent)
	}
	checkDue(t, db, "migration")
}

// A binding or unbinding cancels the title's permanent park outright; a
// rekey keeps the job's intent and releases it with the binding revisions
// the rekey wrote. Other titles and evidence waits stay as they are.
func TestParkAtBindingChanges(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	n := int64(0)
	park := func(class string) Job {
		n++
		k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(n)}, owner))
		return must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: JobParked, WaitUntil: Passive, Park: class}))
	}
	bindTo := func(j Job, h Hold) {
		b := must(s.Bindings(ctx, j.KeepID))[0]
		b.HoldID, b.BoundBy = h.ID, BoundByMatch
		check(t, s.Bind(ctx, b))
	}
	bound, other, waits := park(ParkPermanent), park(ParkPermanent), park(ParkEvidence)
	bindTo(bound, must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: "abc"})))
	cancelled(t, s, "bind", bound)
	bindTo(waits, must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: "def"})))
	if j := must(s.Job(ctx, waits.ID)); j.Status != JobParked || j.Park != ParkEvidence {
		t.Error("bind ended an evidence wait", j)
	}
	if j := must(s.Job(ctx, other.ID)); j.Park != ParkPermanent {
		t.Error("bind touched another title", j)
	}
	checkDue(t, db, "bind")

	unbound := park(ParkPermanent)
	bindTo(unbound, must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: "ghi"})))
	// Park the bound title again, then unbind that title.
	unbound = must(s.AddJob(ctx, Job{KeepID: unbound.KeepID, Kind: JobAdd, Status: JobParked, WaitUntil: Passive, Park: ParkPermanent}))
	k := must(s.Bindings(ctx, unbound.KeepID))[0]
	if k.HoldID == 0 {
		t.Fatal("the title to unbind is not bound")
	}
	check(t, s.Unbind(ctx, k))
	cancelled(t, s, "unbind", unbound)

	// A rekey to new content keeps the hold and its bindings' revisions.
	pre := must(s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "pre:1"}))
	rekeyed := park(ParkPermanent)
	held := park(ParkEvidence)
	for _, j := range []Job{rekeyed, held} {
		// Bind first, then park again: the bind cancelled the permanent
		// park; the evidence wait is still active, and AddJob returns it.
		bindTo(j, pre)
	}
	rekeyed = must(s.AddJob(ctx, Job{KeepID: rekeyed.KeepID, Kind: JobAdd, Status: JobParked, WaitUntil: Passive, Park: ParkPermanent}))
	held = must(s.AddJob(ctx, Job{KeepID: held.KeepID, Kind: JobAdd, Status: JobParked, WaitUntil: Passive, Park: ParkEvidence}))
	must(s.RekeyUsenet(ctx, pre.ID, "nzb:1"))
	released(t, s, "rekey", rekeyed)

	// A rekey onto content already held merges the holds and moves the
	// bindings to new revisions, which the released job takes.
	must(s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "nzb:2"}))
	pre = must(s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "pre:2"}))
	merged := park(ParkPermanent)
	bindTo(merged, pre)
	merged = must(s.AddJob(ctx, Job{KeepID: merged.KeepID, Kind: JobAdd, Status: JobParked, WaitUntil: Passive, Park: ParkPermanent}))
	must(s.RekeyUsenet(ctx, pre.ID, "nzb:2"))
	released(t, s, "merging rekey", merged)
	if j := must(s.Job(ctx, held.ID)); j.Park != ParkEvidence {
		t.Error("a rekey released an evidence wait", j)
	}
	checkDue(t, db, "rekey")
}

// A step's deadline is checked against the database clock read when it is
// written: a cooldown that ran out while the write was being fenced is
// stored just after the write, never already due.
func TestStepDeadlineAfterWriteClock(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: JobRunning, OwnerNode: "b", LeaseUntil: clock.t.Add(time.Hour)}))
	out := must(s.Advance(ctx, j, "b", 0, func(st *Store, cur Job, at time.Time, _ bool) (Job, error) {
		due := at.Add(time.Millisecond)
		cur.Status, cur.OwnerNode, cur.LeaseUntil, cur.RetryAt, cur.WaitUntil = JobParked, "", time.Time{}, due, due
		// The database clock passes the deadline before the write reads it.
		clock.db = due.Add(time.Second)
		return cur, nil
	}))
	var due, written int64
	check(t, s.db.QueryRowContext(ctx, `SELECT due_at,updated_at FROM keep_jobs WHERE id=?`, out.ID).Scan(&due, &written))
	if due <= written {
		t.Fatalf("stored deadline %d is not after the write at %d", due, written)
	}
}

// A job closed because no claim can accept it says why, shows as needing
// the owner rather than looking or waiting, and one unreadable job does not
// break the page that lists it.
func TestClosedInvalidJobOnThePage(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	bad := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	good := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(2)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: bad.ID, Kind: JobAdd, Outcome: JobWaiting}))
	must(s.AddJob(ctx, Job{KeepID: good.ID, Kind: JobAdd}))
	must(db.ExecContext(ctx, `UPDATE keep_jobs SET attempts='not json' WHERE id=?`, j.ID))
	page := must(s.Page(ctx, 0, 10, Evidence{}))
	if len(page.Keeps) != 2 {
		t.Fatalf("page lists %d keeps with one unreadable job, want 2", len(page.Keeps))
	}
	if !must(s.CloseInvalid(ctx, j.ID, j.Revision)) {
		t.Fatal("not closed")
	}
	var why string
	check(t, db.QueryRowContext(ctx, `SELECT reason FROM keep_jobs WHERE id=?`, j.ID).Scan(&why))
	if why != ReasonInvalidJob {
		t.Errorf("closed job reason %q, want %q", why, ReasonInvalidJob)
	}
	found := false
	for _, e := range must(s.Page(ctx, 0, 10, Evidence{})).Keeps {
		if e.ID == bad.ID {
			found = true
			if e.Rows[0].State.Kind != NeedsYou {
				t.Errorf("closed job's title shows %v", e.Rows[0].State)
			}
		}
	}
	if !found {
		t.Error("closed job's title missing from the page")
	}
}

// A change that cancels or releases a park locks the parked job before the
// binding, the writers' order: while it waits for the job, it holds no
// binding, so another writer can still take it.
func TestReleaseLockOrder(t *testing.T) {
	s, db, _ := newTestStore(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("SQLite serializes writers at BEGIN")
	}
	ctx := t.Context()
	n := int64(0)
	for _, tc := range []struct {
		name    string
		usenet  bool
		release bool
		change  func(Job) error
	}{
		{"bind", false, false, func(j Job) error {
			h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: "abc"}))
			b := must(s.Bindings(ctx, j.KeepID))[0]
			b.HoldID, b.BoundBy = h.ID, BoundByMatch
			return s.Bind(ctx, b)
		}},
		{"unbind", true, false, func(j Job) error { return s.Unbind(ctx, must(s.Bindings(ctx, j.KeepID))[0]) }},
		{"rekey", true, true, func(j Job) error {
			_, err := s.RekeyUsenet(ctx, must(s.Bindings(ctx, j.KeepID))[0].HoldID, "nzb:"+strconv.FormatInt(j.ID, 10))
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n++
			k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(n)}, owner))
			if tc.usenet {
				h := must(s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "pre:" + strconv.FormatInt(n, 10)}))
				b := must(s.Bindings(ctx, k.ID))[0]
				b.HoldID, b.BoundBy = h.ID, BoundByMatch
				check(t, s.Bind(ctx, b))
			}
			j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: JobParked, WaitUntil: Passive, Park: ParkPermanent}))
			holder := must(db.BeginTx(ctx, nil))
			defer holder.Rollback()
			must(holder.ExecContext(ctx, `SELECT id FROM keep_jobs WHERE id=? FOR UPDATE`, j.ID))
			var pid int
			check(t, holder.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
			done := make(chan error, 1)
			go func() { done <- tc.change(j) }()
			deadline := time.Now().Add(30 * time.Second)
			for {
				var waiting int
				// A backend waiting on the holder: the change, blocked on the job.
				check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid))`, pid).Scan(&waiting))
				if waiting > 0 {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("the change did not wait for the parked job: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatal("the change never waited")
				}
				time.Sleep(time.Millisecond)
			}
			other := must(db.BeginTx(ctx, nil))
			_, err := other.ExecContext(ctx, `SELECT 1 FROM keep_bindings WHERE keep_id=? AND title_key=? FOR UPDATE NOWAIT`, k.ID, k.TitleKey)
			check(t, other.Rollback())
			if err != nil {
				t.Fatalf("the waiting change holds the binding: %v", err)
			}
			check(t, holder.Rollback())
			check(t, <-done)
			if tc.release {
				released(t, s, tc.name, j)
			} else {
				cancelled(t, s, tc.name, j)
			}
		})
	}
}

// Every committed change that creates, replaces or invalidates work runs
// each in-transaction function once inside its transaction and each local
// function once after commit; work in a caller's transaction runs the first
// on that transaction and the second only when the caller reports its
// commit; the runner's own progress runs neither.
func TestChangeHook(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	var calls, inTx atomic.Int32
	var seen atomic.Pointer[sql.Tx]
	remove := s.OnChange(func(context.Context) { calls.Add(1) })
	defer remove()
	defer s.OnChangeTx(func(_ context.Context, tx *sql.Tx) error {
		inTx.Add(1)
		seen.Store(tx)
		return nil
	})()
	// Each change is one wake and one in-transaction call; a caller's
	// transaction carries one per write made in it.
	expectTx := func(name string, want, wantTx int32, do func()) {
		t.Helper()
		calls.Store(0)
		inTx.Store(0)
		do()
		if got, gotTx := calls.Load(), inTx.Load(); got != want || gotTx != wantTx {
			t.Errorf("%s: %d wakes and %d in-transaction calls, want %d and %d", name, got, gotTx, want, wantTx)
		}
	}
	expect := func(name string, want int32, do func()) {
		t.Helper()
		expectTx(name, want, want, do)
	}
	var k Keep
	var j Job
	expect("keep", 1, func() { k = must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner)) })
	// A Keep press creates the title and its job in one change.
	expect("keep press", 1, func() { must(s.add(ctx, Keep{TitleKey: core.MovieKey(5)}, owner, "press")) })
	expect("job", 1, func() { j = must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd})) })
	expect("existing job", 0, func() { must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd})) })
	expect("supersede", 1, func() { j = must(s.SupersedeJob(ctx, j, JobRetry)) })
	expect("update job", 1, func() { j = must(s.UpdateJob(ctx, j)) })
	j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "a", clock.t.Add(time.Hour)
	j = must(s.UpdateJob(ctx, j))
	expect("runner progress", 0, func() {
		must(s.Advance(ctx, j, "a", 0, func(_ *Store, cur Job, _ time.Time, _ bool) (Job, error) { return cur, nil }))
	})
	expect("settings", 1, func() { k = must(s.Update(ctx, k)) })
	h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: "abc"}))
	b := must(s.Bindings(ctx, k.ID))[0]
	b.HoldID, b.BoundBy = h.ID, BoundByMatch
	expect("bind", 1, func() { check(t, s.Bind(ctx, b)) })
	expect("route", 0, func() {
		check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", Origin: OriginMatched, Status: RoutePresent}))
	})
	expect("unbind", 1, func() { check(t, s.Unbind(ctx, must(s.Bindings(ctx, k.ID))[0])) })
	expectTx("caller transaction", 1, 2, func() {
		tx := must(db.BeginTx(ctx, nil))
		k2 := must(s.WithTx(tx).Add(ctx, Keep{TitleKey: core.MovieKey(2)}, owner))
		must(s.WithTx(tx).AddJob(ctx, Job{KeepID: k2.ID, Kind: JobAdd}))
		if calls.Load() != 0 || inTx.Load() == 0 || seen.Load() != tx {
			t.Error("the caller's transaction did not carry the change, or it woke before the commit")
		}
		check(t, tx.Commit())
		s.Changed(ctx)
	})
	// The hook queues its notification on the transaction; the rollback
	// drops it, and no wake follows.
	expectTx("caller rollback", 0, 1, func() {
		tx := must(db.BeginTx(ctx, nil))
		must(s.WithTx(tx).Add(ctx, Keep{TitleKey: core.MovieKey(3)}, owner))
		check(t, tx.Rollback())
	})
	expect("unkeep", 1, func() { must(s.RemoveReason(ctx, k.ID, owner)) })
	expect("unkeep of a missing reason", 0, func() { must(s.RemoveReason(ctx, k.ID, owner)) })
	remove()
	calls.Store(0)
	must(s.Add(ctx, Keep{TitleKey: core.MovieKey(4)}, owner))
	if calls.Load() != 0 {
		t.Error("a removed function still runs")
	}
}

// Every subscriber hears every committed change, and a failing
// in-transaction function fails the write.
func TestOnChangeSeveralSubscribers(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	var a, b atomic.Int32
	defer s.OnChange(func(context.Context) { a.Add(1) })()
	defer s.OnChange(func(context.Context) { b.Add(1) })()
	must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	if a.Load() != 1 || b.Load() != 1 {
		t.Fatalf("subscribers heard %d and %d changes, want 1 each", a.Load(), b.Load())
	}
	remove := s.OnChangeTx(func(context.Context, *sql.Tx) error { return errors.New("notification refused") })
	if _, err := s.Add(ctx, Keep{TitleKey: core.MovieKey(2)}, owner); err == nil {
		t.Fatal("a refused notification did not fail the write")
	}
	remove()
	if _, err := s.Find(ctx, core.MovieKey(2), ScopeTitle, AutoSlot); !errors.Is(err, ErrNotFound) || a.Load() != 1 {
		t.Fatalf("the refused write committed or woke: %v", err)
	}
}

// A job whose transaction does not commit wakes nobody.
func TestFailedCommitWakesNobody(t *testing.T) {
	s, db, _ := newTestStore(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("a commit-time failure needs a deferred PostgreSQL constraint")
	}
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	must(db.ExecContext(ctx, `CREATE FUNCTION keep_fail_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused at commit'; END $$`))
	must(db.ExecContext(ctx, `CREATE CONSTRAINT TRIGGER keep_fail_commit AFTER INSERT ON keep_jobs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION keep_fail_commit()`))
	var wakes atomic.Int32
	defer s.OnChange(func(context.Context) { wakes.Add(1) })()
	if _, err := s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}); err == nil {
		t.Fatal("commit did not fail")
	}
	if wakes.Load() != 0 {
		t.Fatalf("%d wakes for a job that was never committed", wakes.Load())
	}
}

// The due pages, the earliest deadlines, the recoveries and the releases
// read their partial indexes, in index order, on a show whose table is
// dominated by finished history and evidence waits, on SQLite and
// PostgreSQL, under custom and generic plans: with a large backlog of due
// work and future waits, and with almost none (a mostly idle table).
func TestDueAndLeasePlans(t *testing.T) {
	t.Run("backlog", func(t *testing.T) { testDuePlans(t, true) })
	t.Run("idle", func(t *testing.T) { testDuePlans(t, false) })
}

func testDuePlans(t *testing.T, backlog bool) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	pg := store.DialectOf(db) == store.Postgres
	now := must(s.DatabaseTime(ctx))
	nowMS := now.UnixMilli()
	show := must(s.Add(ctx, Keep{TitleKey: core.ShowKey(1), Scope: ScopeShow}, owner))
	title := core.EpisodeKey(1, 1, 1)
	next := func() core.RatingKey {
		title++
		return title
	}
	add := func(j Job) Job {
		j.KeepID, j.TitleKey, j.Kind = show.ID, next(), JobAdd
		return must(s.AddJob(ctx, j))
	}
	add(Job{Status: JobDone})
	add(Job{Status: JobParked, WaitUntil: Passive, Park: ParkEvidence})
	add(Job{})
	add(Job{Status: JobParked, WaitUntil: now.Add(7 * 24 * time.Hour)})
	// Grow history and evidence waits by doubling to about 8,000 each, each
	// copy its own title; with a backlog, due work and future waits too.
	for range 13 {
		var low, high int64
		check(t, db.QueryRowContext(ctx, `SELECT MIN(title_key),MAX(title_key) FROM keep_bindings WHERE keep_id=?`, show.ID).Scan(&low, &high))
		shift := high - low + 1
		must(db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) SELECT keep_id,title_key+? FROM keep_bindings WHERE keep_id=?`, shift, show.ID))
		must(db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,wait_until,park,due_at,created_at,updated_at)
 SELECT keep_id,title_key+?,keep_revision,binding_revision,kind,status,wait_until,park,due_at,created_at,updated_at FROM keep_jobs
 WHERE keep_id=? AND (due_at IS NULL OR ?=1)`, shift, show.ID, store.BoolInt(backlog)))
	}
	check(t, db.QueryRowContext(ctx, `SELECT MAX(title_key) FROM keep_bindings WHERE keep_id=?`, show.ID).Scan(&title))
	// A few permanent parks, one bound to a hold.
	var parked []Job
	for range 40 {
		parked = append(parked, add(Job{Status: JobParked, WaitUntil: Passive, Park: ParkPermanent}))
	}
	h := must(s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "pre:1"}))
	b := must(s.Bindings(ctx, show.ID))
	for _, x := range b {
		if x.TitleKey == parked[0].TitleKey {
			x.HoldID, x.BoundBy = h.ID, BoundByMatch
			check(t, s.Bind(ctx, x))
		}
	}
	// The bind cancelled that title's park: park it again, now bound.
	parked[0] = must(s.AddJob(ctx, Job{KeepID: show.ID, TitleKey: parked[0].TitleKey, Kind: JobAdd, Status: JobParked, WaitUntil: Passive, Park: ParkPermanent}))
	// Running work on three nodes, written directly so no lease can expire
	// while the fixture is built.
	for i := range 300 {
		key := next()
		must(db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) VALUES(?,?)`, show.ID, key))
		must(db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,owner_node,lease_until,created_at,updated_at)
 VALUES(?,?,1,1,'add','running',?,?,?,?)`, show.ID, key, string(rune('a'+i%3)), nowMS+int64(i+1)*10_000, nowMS, nowMS))
	}
	var total, done, evidence, due int
	check(t, db.QueryRowContext(ctx, `SELECT COUNT(*), SUM(CASE WHEN status='done' THEN 1 ELSE 0 END), SUM(CASE WHEN park='evidence' THEN 1 ELSE 0 END), COUNT(due_at) FROM keep_jobs WHERE keep_id=?`, show.ID).Scan(&total, &done, &evidence, &due))
	if done < 8000 || evidence < 8000 || backlog != (due > 16000) {
		t.Fatalf("the show has %d jobs: %d finished, %d evidence waits, %d with a deadline", total, done, evidence, due)
	}
	// An open dispatch for every running job, read earliest (the rows the
	// dispatch deadline skips), and one for each of the permanent parks.
	must(db.ExecContext(ctx, `INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
 SELECT 'd'||CAST(id AS TEXT),'p','realdebrid','a','c',CAST(id AS TEXT),'keep-new',id,keep_id,title_key,'','','a','authorized',?,?,? FROM keep_jobs WHERE status='running' OR park='permanent'`, nowMS, nowMS-int64(1<<20), nowMS))
	must(db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=read_at+job_id WHERE job_id IN (SELECT id FROM keep_jobs WHERE park='permanent')`))
	must(db.ExecContext(ctx, "ANALYZE keep_jobs"))
	must(db.ExecContext(ctx, "ANALYZE keep_bindings"))
	must(db.ExecContext(ctx, "ANALYZE keep_dispatches"))
	order := " ORDER BY id" + store.ForUpdate(store.DialectOf(db))
	plans := []planRow{
		{"due page, first", "keep_jobs_due_at", dueFirstSQL + limit(64), []any{1 << 40}},
		{"due jobs", "keep_jobs_due_at", dueJobsSQL + limit(64), nil},
		{"earliest due", "keep_jobs_due_at", earliestDueSQL, nil},
		{"earliest due after", "keep_jobs_due_at", nextDueSQL("CAST(? AS BIGINT)"), []any{nowMS}},
		{"earliest lease", "keep_jobs_lease", earliestLeaseSQL, nil},
		{"earliest lease after", "keep_jobs_lease", nextLeaseSQL("CAST(? AS BIGINT)"), []any{nowMS}},
		{"earliest dispatch", "keep_dispatches_read", earliestDispatchSQL, nil},
		// The deadline read as the runner sends it: one statement.
		{"deadlines", "keep_jobs_due_at&keep_jobs_lease", deadlinesSQL("CAST(? AS BIGINT)"), []any{nowMS, nowMS - 1000, nowMS - 2000}},
		{"deadlines, no anchors", "keep_jobs_due_at&keep_jobs_lease", deadlinesSQL("CAST(? AS BIGINT)"), []any{nowMS, nil, nil}},
		// Several parks are locked in ID order (lockIDs): a sort of the
		// locked set alone, read from its partial index.
		{"lock at start", "keep_jobs_parked", parkedSQL + order, nil},
		{"lock by keep", "keep_jobs_parked", parkedSQL + " AND " + releaseKeep + order, []any{show.ID}},
		{"title park", "keep_jobs_parked", titleParkSQL + order, []any{show.ID, parked[1].TitleKey}},
		{"parked by hold", "keep_bindings_hold", parkedSQL + " AND " + releaseHold + order, []any{h.ID}},
		// The updates then change the locked IDs only.
		{"release locked", "PRIMARY KEY|keep_jobs_pkey", releaseSQL + " IN (?,?,?)", []any{nowMS, parked[1].ID, parked[2].ID, parked[3].ID}},
		{"release one", "PRIMARY KEY|keep_jobs_pkey", releaseRekey + " IN (?)", []any{nowMS, parked[1].ID}},
		{"cancel one", "PRIMARY KEY|keep_jobs_pkey", cancelSQL + " IN (?)", []any{nowMS, parked[1].ID}},
		// The lease recoveries lock the running jobs they return in ID
		// order too, read from the partial indexes of running jobs (the
		// union of a node's own and the expired leases from either), and
		// then requeue the locked IDs.
		{"lock own and expired leases", "keep_jobs_lease|keep_jobs_owner", runningSQL + requeueStart + order, []any{"a", nowMS}},
		{"lock expired leases", "keep_jobs_lease", runningSQL + requeueExpired + order, []any{nowMS}},
		{"requeue locked", "PRIMARY KEY|keep_jobs_pkey", requeueSQL + " IN (?,?)", []any{nowMS, parked[1].ID, parked[2].ID}},
	}
	if pg {
		plans = append(plans, planRow{"due page, next", "keep_jobs_due_at", dueNextSQL + limit(64), []any{0, 5, 1 << 40}})
	} else {
		plans = append(plans, planRow{"due page, same deadline", "keep_jobs_due_at", dueSameSQL + limit(64), []any{0, 5, 1 << 40}},
			planRow{"due page, later deadlines", "keep_jobs_due_at", dueLaterSQL + limit(64), []any{0, 1 << 40}})
	}
	for _, q := range plans {
		plans := map[string]string{"custom": explain(t, db, q.query, q.args)}
		if pg {
			plans["generic"] = genericPlan(t, db, q.query)
		}
		for mode, plan := range plans {
			t.Logf("%s (%s):\n%s", q.name, mode, plan)
			// Alternatives split by |; indexes that must all be read by &.
			ok := false
			for _, alt := range strings.Split(q.index, "|") {
				all := true
				for _, index := range strings.Split(alt, "&") {
					all = all && strings.Contains(plan, index)
				}
				ok = ok || all
			}
			// A release or a lock touches one keep, title, hold or job: it
			// must not walk the show's history.
			walks := strings.Contains(plan, "keep_jobs_keep") || strings.Contains(plan, "keep_jobs_active") || strings.Contains(plan, "SCAN keep_jobs\n")
			sorts := (strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "Sort")) && !strings.HasSuffix(q.query, order)
			if !ok || walks || sorts || strings.Contains(plan, "Seq Scan on keep_jobs") || strings.Contains(plan, "Seq Scan on keep_bindings") || strings.Contains(plan, "SCAN keep_bindings\n") {
				t.Errorf("%s (%s) does not read %s alone, in order:\n%s", q.name, mode, q.index, plan)
			}
		}
	}
}

type planRow struct {
	name  string
	index string // the index it must read; alternatives split by |, all of several by &
	query string
	args  []any
}

func explain(t *testing.T, db *sql.DB, query string, args []any) string {
	t.Helper()
	ctx := t.Context()
	pg := store.DialectOf(db) == store.Postgres
	prefix := "EXPLAIN QUERY PLAN "
	if pg {
		prefix = "EXPLAIN "
	}
	rows := must(db.QueryContext(ctx, prefix+query, args...))
	defer rows.Close()
	var plan string
	for rows.Next() {
		var line string
		if pg {
			check(t, rows.Scan(&line))
		} else {
			var id, parent, unused int
			check(t, rows.Scan(&id, &parent, &unused, &line))
		}
		plan += line + "\n"
	}
	check(t, rows.Err())
	return plan
}

// genericPlan is PostgreSQL's plan for query with no parameter values.
func genericPlan(t *testing.T, db *sql.DB, query string) string {
	t.Helper()
	ctx := t.Context()
	bound, n := store.Rebind(query)
	conn := must(db.Conn(ctx))
	defer conn.Close()
	must(conn.ExecContext(ctx, `SET plan_cache_mode = force_generic_plan`))
	defer conn.ExecContext(context.Background(), `RESET plan_cache_mode`)
	name := "keep_plan_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	must(conn.ExecContext(ctx, `PREPARE `+name+` AS `+bound))
	defer conn.ExecContext(context.Background(), `DEALLOCATE `+name)
	args := make([]string, n)
	for i := range args {
		args[i] = "NULL"
	}
	q := `EXPLAIN EXECUTE ` + name
	if n > 0 {
		q += `(` + strings.Join(args, ",") + `)`
	}
	rows := must(conn.QueryContext(ctx, q))
	defer rows.Close()
	var plan string
	for rows.Next() {
		var line string
		check(t, rows.Scan(&line))
		plan += line + "\n"
	}
	check(t, rows.Err())
	return fmt.Sprint(plan)
}

// Every recovery and repair the runner makes, and its steps, commit only
// under the leadership epoch it led with: a stale leader's call returns
// ErrNotLeader and changes no row, as does a call with no node after a
// step-down left the epoch's row with no node, and the same call under the
// current epoch commits.
func TestRecoveriesAreFenced(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	must(db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,2,'b',0)`))
	n := int64(0)
	add := func(j Job) Job {
		n++
		k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(n)}, owner))
		j.KeepID, j.Kind = k.ID, JobAdd
		return must(s.AddJob(ctx, j))
	}
	add(Job{Status: JobRunning, OwnerNode: "a", LeaseUntil: clock.db.Add(time.Hour)})
	add(Job{Status: JobRunning, OwnerNode: "c", LeaseUntil: clock.db.Add(time.Minute)})
	add(Job{Status: JobParked, WaitUntil: Passive, Park: ParkPermanent})
	invalid := add(Job{})
	must(db.ExecContext(ctx, `UPDATE keep_jobs SET attempts='{' WHERE id=?`, invalid.ID))
	refused := add(Job{RetryAt: clock.db.Add(time.Hour)})
	must(db.ExecContext(ctx, `UPDATE keep_jobs SET due_at=0 WHERE id=?`, refused.ID))
	clock.db = clock.db.Add(2 * time.Minute) // node c's lease ran out
	snapshot := func() string {
		rows := must(db.QueryContext(ctx, `SELECT id,status,revision,COALESCE(due_at,-1),owner_node,lease_until,park,reason FROM keep_jobs ORDER BY id`))
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id, rev, due, lease int64
			var status, node, park, why string
			check(t, rows.Scan(&id, &status, &rev, &due, &node, &lease, &park, &why))
			out = append(out, fmt.Sprint(id, status, rev, due, node, lease, park, why))
		}
		check(t, rows.Err())
		return strings.Join(out, "\n")
	}
	queued := add(Job{})
	calls := []struct {
		name string
		call func(*Store) (bool, error)
	}{
		{"runner step", func(v *Store) (bool, error) {
			cur := must(s.Job(ctx, queued.ID))
			_, err := v.Advance(ctx, cur, v.leader, v.epoch, func(_ *Store, cur Job, at time.Time, _ bool) (Job, error) {
				cur.Status, cur.WaitUntil = JobParked, at.Add(time.Hour)
				return cur, nil
			})
			return err == nil, err
		}},
		{"requeue expired", func(v *Store) (bool, error) { n, err := v.RequeueExpired(ctx); return n > 0, err }},
		{"requeue own", func(v *Store) (bool, error) { n, err := v.Requeue(ctx, "a"); return n > 0, err }},
		{"requeue parked", func(v *Store) (bool, error) { n, err := v.RequeueParked(ctx); return n > 0, err }},
		{"close invalid", func(v *Store) (bool, error) { return v.CloseInvalid(ctx, invalid.ID, invalid.Revision) }},
		{"unblock", func(v *Store) (bool, error) {
			found, err := v.Unblock(ctx, refused.ID, refused.Revision)
			return found == Moved, err
		}},
	}
	stale, current := s.AsLeader("a", 1), s.AsLeader("b", 2)
	for _, c := range calls {
		before := snapshot()
		if changed, err := c.call(stale); !errors.Is(err, ErrNotLeader) || changed {
			t.Errorf("%s under a stale epoch: changed %v, %v; want ErrNotLeader", c.name, changed, err)
		}
		if after := snapshot(); after != before {
			t.Errorf("%s under a stale epoch changed rows:\n%s\nwas\n%s", c.name, after, before)
		}
		must(db.ExecContext(ctx, `UPDATE cluster_leader SET node_id='' WHERE id=1`))
		if changed, err := c.call(s.AsLeader("", 2)); !errors.Is(err, ErrNotLeader) || changed {
			t.Errorf("%s with no node after a step-down: changed %v, %v; want ErrNotLeader", c.name, changed, err)
		}
		if after := snapshot(); after != before {
			t.Errorf("%s with no node after a step-down changed rows:\n%s\nwas\n%s", c.name, after, before)
		}
		must(db.ExecContext(ctx, `UPDATE cluster_leader SET node_id='b' WHERE id=1`))
		if changed, err := c.call(current); err != nil || !changed {
			t.Errorf("%s under the current epoch: changed %v, %v", c.name, changed, err)
		}
	}
}
