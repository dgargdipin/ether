package keep

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The rules under test, stated apart from the code: the store side of
// reconciliation.
//   - A Bind for a job that cannot bind (gone, ended, superseded, or with
//     changed settings or choice) closes the row unpublished. A Bind for a
//     live job that reconciliation settles without a publication keeps the
//     item and the charge as a Follow and makes the job due at the
//     settlement's time, before the row's next reading, so a pass that runs
//     before the job walk can never postpone the job.
//   - A job never begins an add while another add for its title (this job's
//     or an earlier job's of the title, by the jobs' current keys) is open
//     for other content or another account.
//   - A settlement with no evidence at all backs off: the row is never left
//     immediately due. A row without an authorization time is never
//     written and never released; its settlements say so.
//   - A file selection moves the row's reading to after the selection can
//     have left; a dispatch whose selections are spent is never resumed.
//   - Reconciliation decides from a reading only when it began at or after
//     max(row read time, SentBy + 60 s).

// sentBy is the latest an add authorized at t can have left.
func sentBy(t time.Time) time.Time { return t.Add(DispatchSendBound) }

// asJob writes j's status as the test needs it, from the running job
// openAdd returned (its owner and lease still set, so the write is allowed).
func asJob(t *testing.T, s *Store, j Job, status JobStatus, wait time.Time) Job {
	t.Helper()
	j.Status = status
	if status == JobParked {
		j.Outcome, j.WaitUntil = JobWaiting, wait
	}
	return must(s.UpdateJob(t.Context(), j))
}

// rerun claims job id again for node "a" at the clock's time, as the
// runner would before the owner's next inline settlement.
func rerun(t *testing.T, s *Store, clock *testClock, id int64) Job {
	t.Helper()
	_ = must(s.db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='running',owner_node='a',lease_until=?,due_at=NULL,park='' WHERE id=?`, ms(clock.db.Add(90*time.Second)), id))
	return must(s.Job(t.Context(), id))
}

func jobDue(t *testing.T, s *Store, id int64) (int64, bool) {
	t.Helper()
	d, ok := dueAt(must(s.Job(t.Context(), id))).(int64)
	return d, ok
}

// Reconciliation settles a usable item without a publication. A job that
// cannot take it gets its row closed, unpublished; a live one keeps the item
// and charge as a Follow and runs at once, ahead of the row's next reading.
// The owner's inline settlement is unchanged: one download recheck.
func TestReconcileBindWithoutPublication(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	at := testEpoch.Add(10 * time.Minute)
	for i, tc := range []struct {
		name    string
		job     func(j Job) // from the running job of openAdd
		inline  bool
		open    bool
		charged bool
		adopt   bool
	}{
		{"job gone", func(j Job) { must(s.RemoveReason(ctx, j.KeepID, owner)) }, false, false, false, false},
		{"superseded", func(j Job) { must(s.SupersedeJob(ctx, j, JobRetry)) }, false, false, true, false},
		{"settings changed", func(j Job) {
			asJob(t, s, j, JobQueued, time.Time{})
			must(s.Update(ctx, must(s.Get(ctx, j.KeepID))))
		}, false, false, true, false},
		{"choice changed", func(j Job) {
			asJob(t, s, j, JobParked, testEpoch.Add(time.Minute))
			h := must(s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashB}))
			b := must(s.Bindings(ctx, j.KeepID))[0]
			b.HoldID, b.BoundBy = h.ID, BoundByMatch
			check(t, s.Bind(ctx, b))
		}, false, false, true, false},
		{"queued, current", func(j Job) { asJob(t, s, j, JobQueued, time.Time{}) }, false, true, true, true},
		{"waiting, current", func(j Job) { asJob(t, s, j, JobParked, testEpoch.Add(time.Hour)) }, false, true, true, true},
		{"waiting passively, current", func(j Job) {
			j.Status, j.Outcome, j.WaitUntil, j.Park, j.Reason = JobParked, JobWaiting, Passive, ParkEvidence, ReasonUnverified
			must(s.UpdateJob(ctx, j))
		}, false, true, true, true},
		{"inline owner", func(Job) {}, true, true, false, false},
	} {
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, int64(5000+i))
		tc.job(j)
		clock.db = at
		by := leader
		if tc.inline {
			by = inline(renew(t, s, clock, j))
		}
		in := Settlement{DispatchID: d.ID, Reading: complete(at, ItemUsable, "T1"), SentBy: sentBy(d.AuthorizedAt)}
		out, err := s.SettleDispatch(ctx, by, in, park)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		row, open := openRow(t, db, d.ID)
		var routes, adds int
		check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_routes`).Scan(&routes))
		_ = db.QueryRowContext(ctx, `SELECT adds FROM keep_jobs WHERE id=?`, j.ID).Scan(&adds)
		switch {
		case open != tc.open || out.Adopt != tc.adopt || (adds == 1) != tc.charged || routes != 0 || out.Bound:
			t.Errorf("%s: open=%v adopt=%v adds=%d routes=%d %+v", tc.name, open, out.Adopt, adds, routes, out)
		case tc.adopt && (row.State != DispatchPending || row.ItemID != "T1" || !row.Charged || !row.ReadAt.Equal(at.Add(FollowDelay(at.Sub(d.AuthorizedAt), 0)))):
			t.Errorf("%s: row %+v", tc.name, row)
		case tc.inline && (row.State != DispatchAuthorized || row.ItemID != "" || row.Charged || !row.ReadAt.Equal(at.Add(DownloadRecheck))):
			t.Errorf("%s: inline changed: %+v", tc.name, row)
		}
		if tc.adopt {
			if due, ok := jobDue(t, s, j.ID); !ok || due > ms(at) {
				t.Errorf("%s: the job is not due at the settlement (%d, %v), the row reads at %v", tc.name, due, ok, row.ReadAt)
			}
		}
	}
}

// Reconciliation never decides from a reading begun before max(row read
// time, SentBy + 60 s), whatever the reading would decide: bind, adopt,
// follow, resume, a linked failure or a miss. It waits to that point,
// writing no charge and no item. At that point it decides. The owner's
// inline settlement is not delayed for positive evidence.
func TestReconcileRecoveryFloor(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	sec := time.Second
	n := int64(5100)
	pending := func(d Dispatch) {
		_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET item_id='T1',state='pending' WHERE dispatch_id=?`, d.ID))
	}
	selecting := func(d Dispatch) {
		_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET item_id='T1',state='selecting',select_count=1,selected='["1"]' WHERE dispatch_id=?`, d.ID))
	}
	for _, ev := range []struct {
		name   string
		row    func(Dispatch)
		in     func(Dispatch, time.Time) Settlement
		action DispatchAction
	}{
		{"bind", func(Dispatch) {}, func(d Dispatch, r time.Time) Settlement {
			return Settlement{Reading: complete(r, ItemUsable, "T1"), Publication: pubFor(d, "T1")}
		}, DispatchBind},
		{"adopt", func(Dispatch) {}, func(d Dispatch, r time.Time) Settlement { return Settlement{Reading: complete(r, ItemUsable, "T1")} }, DispatchFollow},
		{"follow", pending, func(d Dispatch, r time.Time) Settlement { return Settlement{Reading: complete(r, ItemTransfer, "T1")} }, DispatchFollow},
		{"resume", selecting, func(d Dispatch, r time.Time) Settlement { return Settlement{Reading: complete(r, ItemSelect, "T1")} }, DispatchResume},
		{"linked failure", pending, func(d Dispatch, r time.Time) Settlement { return Settlement{Reading: complete(r, ItemFailed, "T1")} }, DispatchClose},
		{"miss", func(Dispatch) {}, func(d Dispatch, r time.Time) Settlement { return Settlement{Reading: complete(r, ItemAbsent, "")} }, DispatchClose},
	} {
		for _, pushed := range []time.Duration{0, 3 * time.Minute} {
			for _, inlineCaller := range []bool{false, true} {
				if ev.name == "bind" && !inlineCaller {
					continue // reconciliation never publishes: its bind is the adoption
				}
				// The point: SentBy + 60 s = 105 s, or the pushed read time.
				gate := max(105*sec, pushed)
				for _, read := range []time.Duration{gate - time.Millisecond, gate} {
					n++
					clock.db = testEpoch
					j, d := openAdd(t, s, clock, n)
					ev.row(d)
					if pushed > 0 {
						_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=? WHERE dispatch_id=?`, ms(testEpoch.Add(pushed)), d.ID))
					}
					old, _ := openRow(t, db, d.ID)
					by := leader
					if !inlineCaller {
						asJob(t, s, j, JobParked, testEpoch.Add(time.Minute))
					}
					clock.db = testEpoch.Add(read)
					if inlineCaller {
						by = inline(renew(t, s, clock, j))
					}
					in := ev.in(d, testEpoch.Add(read))
					in.DispatchID, in.SentBy = d.ID, sentBy(d.AuthorizedAt)
					out, err := s.SettleDispatch(ctx, by, in, park)
					if err != nil {
						t.Fatalf("%s: %v", ev.name, err)
					}
					row, open := openRow(t, db, d.ID)
					early := read < gate
					name := fmt.Sprintf("%s, pushed %v, inline %v, read at +%v", ev.name, pushed, inlineCaller, read)
					// Inline, only a miss waits for the point (the existing rule).
					waits := early && (!inlineCaller || ev.name == "miss")
					switch {
					case waits && (out.Decision.Action != DispatchWait || !open || row.ItemID != old.ItemID || row.Charged != old.Charged || row.State != old.State || ms(row.ReadAt) < ms(testEpoch.Add(gate))):
						t.Errorf("%s: early evidence decided: %+v row %+v", name, out.Decision, row)
					case !waits && !inlineCaller && ev.name == "resume":
						if out.Decision.Action != DispatchFollow {
							t.Errorf("%s: recorded selection without creation proof must follow", name)
						}
					case !waits && out.Decision.Action != ev.action && !(inlineCaller && ev.name == "adopt" && out.Decision.Action == DispatchWait):
						t.Errorf("%s: %v, want %v", name, out.Decision.Action, ev.action)
					}
				}
			}
		}
	}
}

// A settlement with no evidence at all (no receipt, claim or reading) moves
// an overdue row's reading back by the backoff, so a row whose evidence was
// refused never stays the immediately due head of the due index: here after
// evidence naming two items, which writes nothing.
func TestReconcileParkedRows(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	at := testEpoch.Add(time.Hour)
	n := int64(5300)
	for _, tc := range []struct {
		name string
		row  string // SQL SET clause, or ""
	}{
		{"authorized", ""},
		{"pending", `item_id='T1',state='pending',charged=1`},
		{"selecting", `item_id='T1',state='selecting',select_count=1,selected='["1"]'`},
		{"no authorization time", `authorized_at=0`},
		{"no stamp at all", `authorized_at=0,updated_at=0,read_at=0`},
	} {
		for _, inlineCaller := range []bool{false, true} {
			for _, jitter := range []float64{0, 0.999} {
				n++
				clock.db = testEpoch
				j, d := openAdd(t, s, clock, n)
				if tc.row != "" {
					_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET `+tc.row+` WHERE dispatch_id=?`, d.ID))
				}
				old, _ := openRow(t, db, d.ID)
				by := leader
				if !inlineCaller {
					asJob(t, s, j, JobParked, testEpoch.Add(time.Minute))
				}
				clock.db = at
				if inlineCaller {
					by = inline(renew(t, s, clock, j))
				}
				out, err := s.SettleDispatch(ctx, by, Settlement{DispatchID: d.ID, Jitter: jitter}, park)
				name := fmt.Sprintf("%s, inline %v, jitter %v", tc.name, inlineCaller, jitter)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				row, open := openRow(t, db, d.ID)
				switch {
				case out.Decision.Action != DispatchWait || !open || row.State != old.State || row.ItemID != old.ItemID || row.Charged != old.Charged:
					t.Errorf("%s: %+v row %+v", name, out.Decision, row)
				case row.ReadAt.Before(at.Add(30 * time.Second)):
					t.Errorf("%s: parked only until +%v after the settlement", name, row.ReadAt.Sub(at))
				}
			}
		}
	}
	// Two items: refused, nothing written, the row stays due; the separate
	// evidence-free settlement parks it durably, and each later park backs
	// off at least as far.
	clock.db = testEpoch
	j, d := openAdd(t, s, clock, n+1)
	_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET item_id='T1',state='pending' WHERE dispatch_id=?`, d.ID))
	asJob(t, s, j, JobParked, testEpoch.Add(time.Minute))
	clock.db = at
	before := snapshot(t, db)
	bad := Settlement{DispatchID: d.ID, Reading: complete(at, ItemTransfer, "T2"), SentBy: sentBy(d.AuthorizedAt)}
	if _, err := s.SettleDispatch(ctx, leader, bad, park); !errors.Is(err, errTwoItems) || snapshot(t, db) != before {
		t.Fatalf("two items: %v", err)
	}
	if due, _ := must3(s.DueDispatches(ctx, DueCursor{}, 64)); !slices.ContainsFunc(due, func(x Dispatch) bool { return x.ID == d.ID }) {
		t.Fatal("fixture: the refused row is not due")
	}
	last := at
	for round := range 6 {
		must(s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID}, park))
		row, _ := openRow(t, db, d.ID)
		due, _ := must3(s.DueDispatches(ctx, DueCursor{}, 64))
		if slices.ContainsFunc(due, func(x Dispatch) bool { return x.ID == d.ID }) || row.ReadAt.Before(clock.db.Add(30*time.Second)) || row.ReadAt.Before(last) {
			t.Fatalf("park %d: read at +%v after the settlement, still due %v", round, row.ReadAt.Sub(clock.db), len(due))
		}
		last = row.ReadAt
		clock.db = row.ReadAt
		if _, err := s.SettleDispatch(ctx, leader, bad, park); !errors.Is(err, errTwoItems) {
			t.Fatalf("park %d: two items again: %v", round, err)
		}
	}
}

func must3[A, B any](a A, b B, err error) (A, B) {
	if err != nil {
		panic(err)
	}
	return a, b
}

// No add is stamped without a database time: a zero at the read that
// stamps the row is refused and no row is left.
func TestReconcileZeroStampRefused(t *testing.T) {
	// The second read stamps the row (the first decides only the lease
	// before the insert): a zero there is refused, a zero at the first read
	// never reaches the row.
	for _, zero := range []int{1, 2} {
		t.Run(fmt.Sprintf("read %d", zero), func(t *testing.T) {
			s, db, clock := newTestStore(t)
			j := runningJob(t, s, clock, 1)
			reads := 0
			s.SetDatabaseClock(func(context.Context) (time.Time, error) {
				reads++
				if reads == zero {
					return time.UnixMilli(0), nil
				}
				return clock.db, nil
			})
			_, err := s.BeginDispatch(t.Context(), dispatchFor(j, "acct", hashA))
			var rows, stamped int
			check(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*),COUNT(CASE WHEN authorized_at>0 THEN 1 END) FROM keep_dispatches`).Scan(&rows, &stamped))
			if reads < zero || rows != stamped || zero == 2 && (err == nil || rows != 0) {
				t.Fatalf("%v: %d rows, %d stamped, after %d clock reads", err, rows, stamped, reads)
			}
		})
	}
}

// A row without an authorization time may have sent: it is never released,
// not even by a definite "unsent" receipt, keeps its reserved send, waits
// with backoff, and every settlement of it says so (Settled.Malformed), for
// the caller to report; a well-formed row does not.
func TestReconcileZeroStampRow(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	for i, inlineCaller := range []bool{false, true} {
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, int64(5400+i))
		_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET authorized_at=0 WHERE dispatch_id=?`, d.ID))
		by := leader
		if !inlineCaller {
			asJob(t, s, j, JobParked, testEpoch.Add(time.Minute))
		}
		for round := range 3 {
			clock.db = testEpoch.Add(time.Duration(round+1) * time.Hour)
			if inlineCaller {
				by = inline(rerun(t, s, clock, j.ID))
			}
			in := Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptUnsent}}
			if round == 1 {
				in = Settlement{DispatchID: d.ID}
			}
			out, err := s.SettleDispatch(ctx, by, in, park)
			if err != nil {
				t.Fatalf("inline %v, round %d: %v", inlineCaller, round, err)
			}
			row, open := openRow(t, db, d.ID)
			var reserved int
			check(t, db.QueryRowContext(ctx, reservedSQL, j.ID).Scan(&reserved))
			if out.Decision.Action != DispatchWait || !out.Malformed || !open || row.Charged || reserved != 1 || row.ReadAt.Before(clock.db.Add(30*time.Second)) {
				t.Errorf("inline %v, round %d: %+v open=%v reserved=%d", inlineCaller, round, out.Decision, open, reserved)
			}
		}
	}
	clock.db = testEpoch
	j, d := openAdd(t, s, clock, 5410)
	if out := must(s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptUncertain}}, park)); out.Malformed {
		t.Errorf("a well-formed row reported malformed")
	}
}

// Reconciliation waits for the reading point unless a receipt alone
// decides: that shortcut holds only if the table never lets a reading
// change what a receipt decided. Over the decision table's whole
// enumeration, a decision made without a reading is the decision made with
// any reading.
func TestReconcileReceiptDecidesAlone(t *testing.T) {
	n := 0
	for c := range settleCases {
		bare := SettleDecision(c.d, c.r, c.c, Reading{})
		if bare.Action == DispatchWait {
			continue
		}
		n++
		if got := SettleDecision(c.d, c.r, c.c, c.read); got != bare {
			t.Fatalf("%v: %+v, without the reading %+v", c, got, bare)
		}
	}
	if n == 0 {
		t.Fatal("no case decided by a receipt alone")
	}
	t.Logf("%d cases decided by a receipt alone", n)
}

// A file selection moves the row's next reading to when the selection's
// effect can show: 60 s after the latest it can leave. Never earlier than
// the row's own deadline.
func TestReconcileSelectionReadTime(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	_, d := openAdd(t, s, clock, 5500)
	clock.db = testEpoch.Add(10 * time.Second)
	got := must(s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
	want := clock.db.Add(DispatchSendBound + DispatchReadAfter)
	if row, _ := openRow(t, db, d.ID); !got.ReadAt.Equal(want) || !row.ReadAt.Equal(want) {
		t.Fatalf("read at +%v, want +%v", row.ReadAt.Sub(testEpoch), want.Sub(testEpoch))
	}
	far := testEpoch.Add(time.Hour)
	_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=? WHERE dispatch_id=?`, ms(far), d.ID))
	clock.db = testEpoch.Add(time.Minute)
	if got = must(s.BindSelection(ctx, d.ID, "T1", []string{"2"})); !got.ReadAt.Equal(far) {
		t.Fatalf("a selection moved a later deadline to +%v", got.ReadAt.Sub(testEpoch))
	}
}

// A selection or deferral whose write fails leaves the row as it was (its
// reading included); repeated, it records the selection or moves the
// reading.
func TestReconcileSelectionInterrupted(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	_, d := openAdd(t, s, clock, 5550)
	clock.db = testEpoch.Add(10 * time.Second)
	failing := `CREATE TRIGGER fail_select BEFORE UPDATE ON keep_dispatches BEGIN SELECT RAISE(ABORT,'injected'); END`
	drop := `DROP TRIGGER fail_select`
	if store.DialectOf(db) == store.Postgres {
		_ = must(db.ExecContext(ctx, `CREATE FUNCTION keep_fail_select() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'injected'; END $$ LANGUAGE plpgsql`))
		failing = `CREATE TRIGGER fail_select BEFORE UPDATE ON keep_dispatches FOR EACH ROW EXECUTE FUNCTION keep_fail_select()`
		drop = `DROP TRIGGER fail_select ON keep_dispatches`
	}
	before := snapshot(t, db)
	_ = must(db.ExecContext(ctx, failing))
	_, err := s.BindSelection(ctx, d.ID, "T1", []string{"1"})
	_ = must(db.ExecContext(ctx, drop))
	if err == nil || !strings.Contains(err.Error(), "injected") || snapshot(t, db) != before {
		t.Fatalf("interrupted selection: %v, rows changed %v", err, snapshot(t, db) != before)
	}
	got := must(s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
	if got.SelectCount != 1 || !got.ReadAt.Equal(clock.db.Add(DispatchSendBound+DispatchReadAfter)) {
		t.Fatalf("replayed: %+v", got)
	}
	// The same for a deferral, the other write a page read's caller makes.
	_ = must(db.ExecContext(ctx, `UPDATE keep_jobs SET status='queued',owner_node='',lease_until=0 WHERE id=?`, d.JobID))
	clock.db = testEpoch.Add(time.Hour)
	before = snapshot(t, db)
	_ = must(db.ExecContext(ctx, failing))
	_, err = s.DeferDispatch(ctx, leader, d.ID, 0)
	_ = must(db.ExecContext(ctx, drop))
	if err == nil || !strings.Contains(err.Error(), "injected") || snapshot(t, db) != before {
		t.Fatalf("interrupted deferral: %v, rows changed %v", err, snapshot(t, db) != before)
	}
	if at := must(s.DeferDispatch(ctx, leader, d.ID, 0)); !at.After(clock.db.Add(29 * time.Second)) {
		t.Fatalf("replayed deferral: +%v", at.Sub(clock.db))
	}
}

// A dispatch whose selections are spent is never resumed: whatever asks
// for a selection (an interrupted receipt, or a reading of the item waiting
// for one), the row is followed read-only, stays open, is charged once and
// is read again no sooner than a download recheck and the backoff from
// authorization. A recorded selection alone cannot authorize recovery.
func TestReconcileSpentSelections(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	n := int64(5600)
	for _, spent := range []bool{false, true} {
		for _, inlineCaller := range []bool{false, true} {
			for _, receipt := range []bool{false, true} {
				n++
				clock.db = testEpoch
				j, d := openAdd(t, s, clock, n)
				must(s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
				if spent {
					must(s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
				}
				if !inlineCaller {
					asJob(t, s, j, JobParked, testEpoch.Add(time.Minute))
				}
				clock.db = testEpoch.Add(10 * time.Minute)
				for round := range 8 {
					if round > 0 {
						// The row's next reading.
						row, _ := openRow(t, db, d.ID)
						clock.db = row.ReadAt
					}
					by := leader
					if inlineCaller {
						by = inline(rerun(t, s, clock, j.ID))
					}
					in := Settlement{DispatchID: d.ID, Reading: complete(clock.db, ItemSelect, "T1"), SentBy: sentBy(d.AuthorizedAt), Jitter: 0.5}
					if receipt {
						in = Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptInterrupted, ItemID: "T1"}, Jitter: 0.5}
					}
					out, err := s.SettleDispatch(ctx, by, in, park)
					if err != nil {
						t.Fatalf("spent %v inline %v receipt %v round %d: %v", spent, inlineCaller, receipt, round, err)
					}
					row, open := openRow(t, db, d.ID)
					name := fmt.Sprintf("spent %v, inline %v, receipt %v, round %d", spent, inlineCaller, receipt, round)
					floor := clock.db.Add(max(DownloadRecheck, Backoff(clock.db.Sub(d.AuthorizedAt), 0.5)))
					switch {
					case !spent && !inlineCaller && !receipt:
						if out.Decision.Action != DispatchFollow || row.State != DispatchPending {
							t.Errorf("%s: unproved recovery %v %s", name, out.Decision.Action, row.State)
						}
					case !spent && (out.Decision.Action != DispatchResume || row.State != DispatchSelecting):
						t.Errorf("%s: %v %s", name, out.Decision.Action, row.State)
					case spent && (out.Decision.Action != DispatchFollow || !open || row.State != DispatchPending || row.ItemID != "T1" || !row.Charged || row.ReadAt.Before(floor)):
						t.Errorf("%s: %v open=%v row %+v, read at +%v, want at least +%v", name, out.Decision.Action, open, row, row.ReadAt.Sub(clock.db), floor.Sub(clock.db))
					case must(s.Job(ctx, j.ID)).Adds != 1:
						t.Errorf("%s: adds %d", name, must(s.Job(ctx, j.ID)).Adds)
					}
					if !spent {
						break
					}
				}
			}
		}
	}
}

// One open add per title: while an add of a title's job, or of an earlier
// job of the title, is open, the title begins no add for other content or
// on another account; the same content on the same account is the unique
// key's refusal. Earlier jobs are found by the jobs' current keys, never
// the dispatch's copy of the title key. Once the open add is settled the
// title may add again; other titles are never held.
func TestReconcileTitleAddGate(t *testing.T) {
	ctx := t.Context()
	claim := func(t *testing.T, s *Store, clock *testClock, j Job) Job { return rerun(t, s, clock, j.ID) }
	for _, tc := range []struct {
		name string
		// next returns the job that tries the second add after the first,
		// d, was begun by job j.
		next    func(t *testing.T, s *Store, clock *testClock, j Job, d Dispatch) Job
		account string
		hash    string
		want    error
	}{
		{"same job, other content", func(_ *testing.T, _ *Store, _ *testClock, j Job, _ Dispatch) Job { return j }, "acct", hashB, ErrTitleAddOpen},
		{"same job, other account", func(_ *testing.T, _ *Store, _ *testClock, j Job, _ Dispatch) Job { return j }, "acct2", hashA, ErrTitleAddOpen},
		{"same job, same content and account", func(_ *testing.T, _ *Store, _ *testClock, j Job, _ Dispatch) Job { return j }, "acct", hashA, ErrDispatchOpen},
		{"successor, other content", func(t *testing.T, s *Store, c *testClock, j Job, _ Dispatch) Job {
			return claim(t, s, c, must(s.SupersedeJob(ctx, j, JobRetry)))
		}, "acct", hashB, ErrTitleAddOpen},
		{"successor after a re-key", func(t *testing.T, s *Store, c *testClock, j Job, _ Dispatch) Job {
			key := core.MovieKey(77)
			_ = must(s.db.ExecContext(ctx, `UPDATE keep_titles SET title_key=? WHERE id=?`, key, j.KeepID))
			_ = must(s.db.ExecContext(ctx, `UPDATE keep_bindings SET title_key=? WHERE keep_id=?`, key, j.KeepID))
			return claim(t, s, c, must(s.SupersedeJob(ctx, must(s.Job(ctx, j.ID)), JobRetry)))
		}, "acct2", hashB, ErrTitleAddOpen},
		{"successor once the add is settled", func(t *testing.T, s *Store, c *testClock, j Job, d Dispatch) Job {
			next := must(s.SupersedeJob(ctx, j, JobRetry))
			must(s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptRejected}}, park))
			return claim(t, s, c, next)
		}, "acct", hashB, nil},
		{"another title", func(t *testing.T, s *Store, c *testClock, _ Job, _ Dispatch) Job { return runningJob(t, s, c, 2) }, "acct", hashB, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, clock := newTestStore(t)
			j := runningJob(t, s, clock, 1)
			d := must(s.BeginDispatch(ctx, dispatchFor(j, "acct", hashA)))
			next := tc.next(t, s, clock, j, d)
			_, err := s.BeginDispatch(ctx, dispatchFor(next, tc.account, tc.hash))
			switch {
			case tc.want == nil && err != nil, tc.want != nil && !errors.Is(err, tc.want):
				t.Fatalf("got %v, want %v", err, tc.want)
			case tc.want == ErrDispatchOpen && errors.Is(err, ErrTitleAddOpen):
				t.Fatalf("the unique key's refusal reported as the title's: %v", err)
			}
			var rows int
			check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_dispatches`).Scan(&rows))
			if want := map[bool]int{true: 1, false: 2}[tc.want != nil]; rows != want && tc.name != "successor once the add is settled" {
				t.Fatalf("%d rows, want %d", rows, want)
			}
		})
	}
}

// The open adds of a title are those of every job of the title by the
// jobs' current keys: after a re-key they are found under the new key and
// not the old one, whatever the dispatch row copied; other titles' are not.
func TestReconcileTitleDispatches(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	j := runningJob(t, s, clock, 1)
	d := must(s.BeginDispatch(ctx, dispatchFor(j, "acct", hashA)))
	other := runningJob(t, s, clock, 2)
	must(s.BeginDispatch(ctx, dispatchFor(other, "acct", hashB)))
	next := must(s.SupersedeJob(ctx, j, JobRetry))
	ids := func(keepID int64, title core.RatingKey) []string {
		var out []string
		for _, x := range must(s.TitleDispatches(ctx, keepID, title)) {
			out = append(out, x.ID)
		}
		return out
	}
	if got := ids(next.KeepID, next.TitleKey); !slices.Equal(got, []string{d.ID}) {
		t.Fatalf("title's open adds %v, want %v", got, []string{d.ID})
	}
	old, key := j.TitleKey, core.MovieKey(77)
	_ = must(db.ExecContext(ctx, `UPDATE keep_titles SET title_key=? WHERE id=?`, key, j.KeepID))
	_ = must(db.ExecContext(ctx, `UPDATE keep_bindings SET title_key=? WHERE keep_id=?`, key, j.KeepID))
	if got, stale := ids(j.KeepID, key), ids(j.KeepID, old); !slices.Equal(got, []string{d.ID}) || len(stale) != 0 {
		t.Fatalf("after a re-key: new key %v, old key %v", got, stale)
	}
}
