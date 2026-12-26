package runner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// reconFake is the debrid side of a pass: a scripted removal page and a
// scripted settlement per due open add, both recording their calls in the
// order they come, with the job steps.
type reconFake struct {
	mu     sync.Mutex
	log    []string
	clock  *fakeClock
	pages  func(after string, now time.Time) debrid.KeepRemovalPage
	answer func(d keep.Dispatch, now time.Time) (keep.Settlement, error)
	// during runs inside every provider-facing call (tests of rule 5).
	during func(d keep.Dispatch)
}

func (f *reconFake) note(s string) {
	f.mu.Lock()
	f.log = append(f.log, s)
	f.mu.Unlock()
}

func (f *reconFake) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.log
	f.log = nil
	return out
}

func (f *reconFake) reconcile() *Reconcile {
	return &Reconcile{
		Removals: func(ctx context.Context, clock func(context.Context) (time.Time, error), after string, limit int, _ debrid.KeepRemovalFence) (debrid.KeepRemovalPage, error) {
			f.note("removals " + after)
			if f.during != nil {
				f.during(keep.Dispatch{})
			}
			now := must(clock(ctx))
			if f.pages == nil || limit != pageSize {
				return debrid.KeepRemovalPage{}, nil
			}
			return f.pages(after, now), nil
		},
		Evidence: func() func(context.Context, keep.Dispatch) (keep.Settlement, error) {
			f.note("pass")
			return func(ctx context.Context, d keep.Dispatch) (keep.Settlement, error) {
				f.note("evidence " + d.ID)
				if f.during != nil {
					f.during(d)
				}
				return f.answer(d, must(f.clock.database(ctx)))
			}
		},
	}
}

// turnEnv drives leader turns directly: node "a" leads at epoch 1.
type turnEnv struct {
	t       *testing.T
	db      *sql.DB
	clock   *fakeClock
	base    *keep.Store
	w       worker
	fake    *reconFake
	started bool
	steps   map[int64]int
}

func newTurnEnv(t *testing.T) *turnEnv {
	db := store.OpenTest(t)
	clock := &fakeClock{at: epoch}
	base := keep.NewStore(db, clock.now)
	base.SetDatabaseClock(clock.database)
	must(db.ExecContext(t.Context(), `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,1,'a',0)`))
	e := &turnEnv{t: t, db: db, clock: clock, base: base, fake: &reconFake{clock: clock}, steps: map[int64]int{}}
	e.fake.answer = func(d keep.Dispatch, now time.Time) (keep.Settlement, error) {
		return keep.Settlement{Reading: keep.Reading{State: keep.ReadFailed}}, nil
	}
	e.term(base, "a", 1)
	return e
}

// term starts a new term of node at ep over st: nothing carried over.
func (e *turnEnv) term(st *keep.Store, node string, ep int64) {
	e.w = worker{store: st.AsLeader(node, ep), node: node, epoch: ep, rec: e.fake.reconcile(), rs: &reconState{}}
	e.started = false
}

func (e *turnEnv) turn() verdict {
	return e.w.turn(e.t.Context(), &e.started, func() Step {
		return stepFunc(func(_ context.Context, j keep.Job) Result {
			e.fake.note(fmt.Sprintf("step %d", j.ID))
			e.steps[j.ID]++
			return Result{Verdict: AwaitingAdd}
		})
	})
}

// waitingAdd is a job of title n whose add answered nothing usable: its row
// and the job wait for the reading at authorization + 60 s.
func (e *turnEnv) waitingAdd(n int64) (keep.Job, keep.Dispatch) {
	j, d := claimedAdd(e.t, e.w.store, e.w, n)
	uncertain := Result{Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptUncertain}}}
	check(e.t, e.w.run(e.t.Context(), j, stepFunc(func(context.Context, keep.Job) Result { return uncertain }), nil, nil))
	return j, d
}

// stored is what the database holds for a job and its row, read directly.
type stored struct {
	open                 bool
	readAt               int64
	charged              bool
	state, item          string
	job                  keep.Job
	due, lease           int64 // job due_at (0: none), lease_until
	running              bool
	unreadableRowColumns bool
}

func (e *turnEnv) stored(jobID int64, rowID string) stored {
	e.t.Helper()
	ctx := e.t.Context()
	var s stored
	err := e.db.QueryRowContext(ctx, `SELECT read_at,charged,state,item_id FROM keep_dispatches WHERE dispatch_id=?`, rowID).Scan(&s.readAt, &s.charged, &s.state, &s.item)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		// A row the test made unreadable: read its deadline alone.
		s.unreadableRowColumns = true
		s.open = true
		check(e.t, e.db.QueryRowContext(ctx, `SELECT read_at FROM keep_dispatches WHERE dispatch_id=?`, rowID).Scan(&s.readAt))
	default:
		s.open = true
	}
	var due sql.NullInt64
	var status string
	check(e.t, e.db.QueryRowContext(ctx, `SELECT due_at,lease_until,status FROM keep_jobs WHERE id=?`, jobID).Scan(&due, &s.lease, &status))
	s.due, s.running = due.Int64, status == string(keep.JobRunning)
	if j, err := e.base.Job(ctx, jobID); err == nil {
		s.job = j
	}
	return s
}

// wake is the earliest stored deadline the runner must wake for, read from
// the rows: the row's reading unless its job runs, the job's deadline, a
// running lease, and the removal deadline given.
func (s stored) wake(removal time.Time) int64 {
	var at []int64
	if s.open && !s.running {
		at = append(at, s.readAt)
	}
	if s.due > 0 {
		at = append(at, s.due)
	}
	if s.running {
		at = append(at, s.lease)
	}
	if !removal.IsZero() {
		at = append(at, removal.UnixMilli())
	}
	if len(at) == 0 {
		return 0
	}
	return slices.Min(at)
}

// warnings records the operator notes logged while a test runs.
type warnings struct {
	mu   sync.Mutex
	recs []string
}

func (w *warnings) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }
func (w *warnings) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool { fmt.Fprintf(&b, " %s=%v", a.Key, a.Value); return true })
	w.mu.Lock()
	w.recs = append(w.recs, b.String())
	w.mu.Unlock()
	return nil
}
func (w *warnings) WithAttrs([]slog.Attr) slog.Handler { return w }
func (w *warnings) WithGroup(string) slog.Handler      { return w }

func (w *warnings) take() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.recs
	w.recs = nil
	return out
}

func recordWarnings(t *testing.T) *warnings {
	w := &warnings{}
	old := slog.Default()
	slog.SetDefault(slog.New(w))
	t.Cleanup(func() { slog.SetDefault(old) })
	return w
}

// matching counts the notes containing every part.
func matching(recs []string, parts ...string) int {
	n := 0
	for _, r := range recs {
		all := true
		for _, p := range parts {
			all = all && strings.Contains(r, p)
		}
		if all {
			n++
		}
	}
	return n
}

// One leader turn with one open add whose reading is due, per outcome of
// its evidence: the pass works removals first, then the due adds, then the
// job walk; the outcome reaches the store; a row it cannot settle is
// deferred once; a running job's row is left alone; each note is logged
// once; and the turn ends asleep (no repeat) until the earliest stored
// deadline. Then the turns go on to each next wake: no turn repeats more
// than twice in a row, and none runs a row before its stored reading.
func TestReconcileTurn(t *testing.T) {
	usable := func(d keep.Dispatch, now time.Time) (keep.Settlement, error) {
		return keep.Settlement{Reading: keep.Reading{State: keep.ReadLookup, At: now, Item: keep.ItemUsable, ItemID: "T1"}}, nil
	}
	transfer := func(d keep.Dispatch, now time.Time) (keep.Settlement, error) {
		return keep.Settlement{Reading: keep.Reading{State: keep.ReadLookup, At: now, Item: keep.ItemTransfer, ItemID: "T1"}}, nil
	}
	miss := func(d keep.Dispatch, now time.Time) (keep.Settlement, error) {
		return keep.Settlement{Reading: keep.Reading{State: keep.ReadLookup, At: now, Item: keep.ItemAbsent}}, nil
	}
	failed := func(d keep.Dispatch, now time.Time) (keep.Settlement, error) {
		return keep.Settlement{Reading: keep.Reading{State: keep.ReadFailed}}, errors.New("account unreadable")
	}
	otherItem := func(d keep.Dispatch, now time.Time) (keep.Settlement, error) {
		return keep.Settlement{Reading: keep.Reading{State: keep.ReadComplete, At: now, Item: keep.ItemUsable, ItemID: "T2"}}, nil
	}
	for _, tc := range []struct {
		name    string
		answer  func(keep.Dispatch, time.Time) (keep.Settlement, error)
		prepare func(e *turnEnv, j keep.Job, d keep.Dispatch)
		running bool // the job holds a live lease of this node from before the turn
		// What the turn must leave.
		evidence bool   // the row's evidence was read
		open     bool   // the row is open
		state    string // its state when open and readable
		moved    bool   // its reading moved past the turn's time
		charged  bool
		stepped  bool // the job ran in the walk of the same turn
		outcome  keep.JobOutcome
		reason   string
		note     string // the list the turn's one note names the row in; "": no note
	}{
		{name: "present and usable: adopted", answer: usable, evidence: true, open: true, state: keep.DispatchPending, moved: true, charged: true, stepped: true, outcome: keep.JobWaiting, reason: keep.ReasonAwaitingAdd},
		{name: "present and downloading: followed", answer: transfer, evidence: true, open: true, state: keep.DispatchPending, moved: true, charged: true, outcome: keep.JobDownloading},
		{name: "clean miss: closed", answer: miss, evidence: true, charged: true, stepped: true, outcome: keep.JobWaiting, reason: keep.ReasonAwaitingAdd},
		{name: "account unreadable: waits", answer: failed, evidence: true, open: true, state: keep.DispatchAuthorized, moved: true, outcome: keep.JobWaiting, reason: keep.ReasonAccountUnreadable,
			note: "read_failed"},
		{name: "row that does not decode: deferred", answer: usable, prepare: func(e *turnEnv, _ keep.Job, d keep.Dispatch) {
			must(e.db.ExecContext(e.t.Context(), `UPDATE keep_dispatches SET private=2 WHERE dispatch_id=?`, d.ID))
		}, open: true, state: keep.DispatchAuthorized, moved: true, stepped: true, outcome: keep.JobWaiting, reason: keep.ReasonAwaitingAdd, note: "unreadable"},
		{name: "evidence naming another item: refused and deferred", answer: otherItem, prepare: func(e *turnEnv, _ keep.Job, d keep.Dispatch) {
			must(e.db.ExecContext(e.t.Context(), `UPDATE keep_dispatches SET item_id='T1' WHERE dispatch_id=?`, d.ID))
		}, evidence: true, open: true, state: keep.DispatchAuthorized, moved: true, stepped: true, outcome: keep.JobWaiting, reason: keep.ReasonAwaitingAdd, note: "refused"},
		{name: "job whose attempts do not decode: refused and deferred", answer: usable, prepare: func(e *turnEnv, j keep.Job, _ keep.Dispatch) {
			must(e.db.ExecContext(e.t.Context(), `UPDATE keep_jobs SET attempts='{' WHERE id=?`, j.ID))
		}, evidence: true, open: true, state: keep.DispatchAuthorized, moved: true, note: "refused"},
		{name: "no authorization time: waits and is reported", answer: failed, prepare: func(e *turnEnv, _ keep.Job, d keep.Dispatch) {
			must(e.db.ExecContext(e.t.Context(), `UPDATE keep_dispatches SET authorized_at=0 WHERE dispatch_id=?`, d.ID))
		}, evidence: true, open: true, state: keep.DispatchAuthorized, moved: true, outcome: keep.JobWaiting, reason: keep.ReasonAccountUnreadable,
			note: "no_authorization_time"},
		{name: "running job: left to its owner", answer: usable, running: true, evidence: true, open: true, state: keep.DispatchAuthorized},
		{name: "running job, failed read: left to its owner, not reported", answer: failed, running: true, evidence: true, open: true, state: keep.DispatchAuthorized},
		{name: "running job, row that does not decode: left to its owner, not reported", answer: usable, running: true, prepare: func(e *turnEnv, _ keep.Job, d keep.Dispatch) {
			must(e.db.ExecContext(e.t.Context(), `UPDATE keep_dispatches SET private=2 WHERE dispatch_id=?`, d.ID))
		}, open: true, state: keep.DispatchAuthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			notes := recordWarnings(t)
			e := newTurnEnv(t)
			e.fake.answer = tc.answer
			var j keep.Job
			var d keep.Dispatch
			if tc.running {
				j, d = claimedAdd(t, e.w.store, e.w, 1)
				e.started = true // this term has run; its own lease is live
			} else {
				j, d = e.waitingAdd(1)
			}
			e.clock.add(61 * time.Second) // the row's reading is due; a lease is still live
			if tc.name == "clean miss: closed" {
				// The first due read is too early to prove absence.
				if v := e.turn(); v.err != nil || !e.stored(j.ID, d.ID).open {
					t.Fatalf("closed before the latest send plus grace: %+v", v)
				}
				e.fake.calls()
				e.clock.add(keep.DispatchSendBound)
			}
			if tc.prepare != nil {
				tc.prepare(e, j, d)
			}
			before := e.stored(j.ID, d.ID)
			notes.take()
			v := e.turn()
			now := must(e.base.DatabaseTime(ctx))
			after := e.stored(j.ID, d.ID)
			calls := e.fake.calls()

			// Order: removals, the pass, its rows, then the walk.
			want := []string{"removals ", "pass"}
			if tc.evidence {
				want = append(want, "evidence "+d.ID)
			}
			if tc.stepped {
				want = append(want, fmt.Sprintf("step %d", j.ID))
			}
			if !slices.Equal(calls, want) {
				t.Fatalf("calls %q, want %q", calls, want)
			}
			if v.err != nil || v.again {
				t.Fatalf("turn: again=%v err=%v", v.again, v.err)
			}
			// The store.
			switch {
			case after.open != tc.open:
				t.Fatalf("row open %v, want %v", after.open, tc.open)
			case tc.open && !after.unreadableRowColumns && after.state != tc.state:
				t.Fatalf("row state %q, want %q", after.state, tc.state)
			case tc.open && tc.moved != (after.readAt > now.UnixMilli()):
				t.Fatalf("row reads at %v (turn at %v), moved want %v", after.readAt, now.UnixMilli(), tc.moved)
			case tc.open && !tc.moved && after.readAt != before.readAt:
				t.Fatalf("row left alone moved from %d to %d", before.readAt, after.readAt)
			case tc.charged != (after.job.Adds == 1):
				t.Fatalf("job adds %d, charged want %v", after.job.Adds, tc.charged)
			case tc.running && (!after.running || after.job.Revision != before.job.Revision):
				t.Fatalf("running job touched: %+v", after.job)
			case !tc.running && after.job.ID != 0 && (after.job.Outcome != tc.outcome || after.job.Reason != tc.reason):
				t.Fatalf("job %+v, want outcome %q reason %q", after.job, tc.outcome, tc.reason)
			case tc.open && tc.state == keep.DispatchPending && after.item != "T1":
				t.Fatalf("row follows %q", after.item)
			}
			if tc.outcome == keep.JobDownloading && after.due != after.readAt {
				t.Fatalf("followed job due %d, row reads at %d", after.due, after.readAt)
			}
			// Notes: at most one per pass, naming the row.
			got := notes.take()
			if tc.note == "" {
				if n := matching(got, "keep reconciliation"); n != 0 {
					t.Fatalf("notes %q", got)
				}
			} else if n := matching(got, "could not settle", tc.note+"=["+d.ID+"]"); n != 1 || matching(got, "keep reconciliation") != 1 {
				t.Fatalf("notes %q, want one with %q", got, tc.note)
			}
			// The next wake is the earliest stored deadline.
			if w := after.wake(time.Time{}); v.d.Next.UnixMilli() != w {
				t.Fatalf("next wake %v, want the stored %v", v.d.Next.UnixMilli(), w)
			}

			// Many turns: always to the next wake, never a spin.
			repeats := 0
			for i := 0; i < 60; i++ {
				if v.again {
					if repeats++; repeats > 2 {
						t.Fatalf("turn %d repeated %d times", i, repeats)
					}
				} else {
					repeats = 0
					if v.d.Next.IsZero() {
						break
					}
					e.clock.add(v.d.Next.Sub(v.d.Now))
				}
				e.fake.calls()
				v = e.turn()
				if errors.Is(v.err, errLeft) {
					v.err = nil // the corrupt job's claim is refused and retried
				}
				check(t, v.err)
				if !v.again && !v.d.Next.IsZero() && !v.d.Next.After(v.d.Now) {
					t.Fatalf("turn %d sleeps until %v at %v", i, v.d.Next, v.d.Now)
				}
				if w := e.stored(j.ID, d.ID).wake(time.Time{}); !v.again && (v.d.Next.IsZero() != (w == 0) || !v.d.Next.IsZero() && v.d.Next.UnixMilli() != w) {
					t.Fatalf("turn %d wakes at %v, want the stored %v", i, v.d.Next.UnixMilli(), w)
				}
			}
		})
	}
}

// Only a matching item proves presence. Each unresolved record names the reason.
func TestReconcileLeftoverReasons(t *testing.T) {
	notes := recordWarnings(t)
	e := newTurnEnv(t)
	for _, tc := range []struct {
		reason debrid.KeepLeftoverReason
		want   string
	}{
		{debrid.KeepLeftoverPresent, "still on its account"},
		{debrid.KeepLeftoverNoAccount, "no matching account"},
		{debrid.KeepLeftoverNoLookup, "no by-id lookup"},
		{debrid.KeepLeftoverOtherItem, "id names another item"},
		{debrid.KeepLeftoverBadID, "invalid item id"},
	} {
		e.fake.pages = func(string, time.Time) debrid.KeepRemovalPage {
			return debrid.KeepRemovalPage{Leftovers: []debrid.KeepLeftover{{ClaimID: "c7", ProviderID: "rd-1", ItemID: "T7", Reason: tc.reason}}}
		}
		if v := e.turn(); v.err != nil {
			t.Fatal(v.err)
		}
		got := notes.take()
		if len(got) != 1 || matching(got, tc.want, "claim=c7", "provider=rd-1", "item=T7") != 1 ||
			tc.reason != debrid.KeepLeftoverPresent && matching(got, "still on its account") != 0 {
			t.Errorf("want %q, got %q", tc.want, got)
		}
	}
}

// The removal walk takes one page per turn: the next page runs at once
// (the turn repeats), the last one ends the walk, and the walk's earliest
// record (over all its pages) is a wake time until the next walk. Each
// leftover is logged once.
func TestReconcileRemovalWalk(t *testing.T) {
	notes := recordWarnings(t)
	e := newTurnEnv(t)
	e.fake.answer = nil // no open add
	e.fake.pages = func(after string, now time.Time) debrid.KeepRemovalPage {
		switch after {
		case "":
			return debrid.KeepRemovalPage{Removed: 1, Next: "c64", NextAt: now.Add(2 * time.Minute),
				Leftovers: []debrid.KeepLeftover{{ClaimID: "c7", ProviderID: "rd-1", ItemID: "T7"}}}
		case "c64":
			return debrid.KeepRemovalPage{Next: "", NextAt: now.Add(3 * time.Minute)}
		}
		t.Fatalf("page after %q", after)
		return debrid.KeepRemovalPage{}
	}
	start := must(e.base.DatabaseTime(t.Context()))
	v := e.turn()
	if !v.again || v.err != nil {
		t.Fatalf("first page: %+v", v)
	}
	if got := notes.take(); len(got) != 1 || matching(got, "still on its account", "claim=c7", "item=T7") != 1 {
		t.Fatalf("notes %q", got)
	}
	// The last page's record is later than the first page's: the walk's
	// earliest stands.
	v = e.turn()
	if v.again || v.err != nil || !v.d.Next.Equal(start.Add(2*time.Minute)) {
		t.Fatalf("last page: %+v, want a wake at %v", v, start.Add(2*time.Minute))
	}
	if got := notes.take(); len(got) != 0 {
		t.Fatalf("notes %q", got)
	}
	if calls := e.fake.calls(); !slices.Equal(calls, []string{"removals ", "pass", "removals c64", "pass"}) {
		t.Fatalf("calls %q", calls)
	}
	// A turn before that time (a wake) starts a new walk and keeps the
	// wake; at that time the walk runs again.
	e.fake.pages = func(after string, now time.Time) debrid.KeepRemovalPage {
		return debrid.KeepRemovalPage{NextAt: start.Add(3 * time.Minute)}
	}
	if v = e.turn(); v.again || !v.d.Next.Equal(start.Add(3*time.Minute)) {
		t.Fatalf("early turn: %+v", v)
	}
	e.clock.add(3 * time.Minute)
	e.fake.pages = func(after string, now time.Time) debrid.KeepRemovalPage { return debrid.KeepRemovalPage{} }
	if v = e.turn(); v.again || !v.d.Next.IsZero() {
		t.Fatalf("after the walk: %+v", v)
	}
}

func TestReconcileRemovalWakeFromIdle(t *testing.T) {
	for _, source := range []string{"local commit", "cluster notification"} {
		t.Run(source, func(t *testing.T) {
			h := newHarness(t)
			register := make(chan func(), 1)
			h.rec = &Reconcile{
				SubscribeRemovals: func(wake func()) func() {
					register <- wake
					return func() {}
				},
				Removals: func(ctx context.Context, clock func(context.Context) (time.Time, error), after string, _ int, _ debrid.KeepRemovalFence) (debrid.KeepRemovalPage, error) {
					if after != "" {
						t.Errorf("removal wake resumed past the start: %q", after)
					}
					var pending bool
					err := h.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM debrid_claims WHERE claim_id='new-intent')`).Scan(&pending)
					if err != nil || !pending {
						return debrid.KeepRemovalPage{}, err
					}
					now, err := clock(ctx)
					return debrid.KeepRemovalPage{NextAt: now.Add(time.Minute)}, err
				},
			}
			h.start()
			h.idle()
			_, err := h.db.ExecContext(t.Context(), `INSERT INTO debrid_claims
(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,purpose,state,sent_at,remove_state)
VALUES('new-intent','rd','realdebrid','credential','hash','install','trial','acked',1,'removing')`)
			check(t, err)
			if source == "local commit" {
				(<-register)()
			} else {
				check(t, h.c.Publish(t.Context(), debrid.TopicKeepRemoval, nil))
			}
			if woke := h.settle(); !woke.armed || !woke.deadline.Equal(h.now().Add(time.Minute)) {
				t.Fatalf("committed removal did not wake reconciliation: %+v", woke)
			}
		})
	}
}

// A term that ends between two turns, and a restart (a new store over the
// same database), pick up the same open adds: the former leader can settle,
// defer and recover nothing, and the new term's first pass reads every due
// row and starts the removal walk from the beginning.
func TestReconcileLeaderChangeAndRestart(t *testing.T) {
	ctx := t.Context()
	e := newTurnEnv(t)
	var rows []keep.Dispatch
	var jobs []keep.Job
	for n := int64(1); n <= 3; n++ {
		j, d := e.waitingAdd(n)
		jobs, rows = append(jobs, j), append(rows, d)
	}
	e.fake.pages = func(after string, now time.Time) debrid.KeepRemovalPage {
		return debrid.KeepRemovalPage{Next: "c1"} // a walk that never ends in one turn
	}
	read := func(calls []string) []string {
		var ids []string
		for _, c := range calls {
			if id, ok := strings.CutPrefix(c, "evidence "); ok {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		return ids
	}
	all := []string{rows[0].ID, rows[1].ID, rows[2].ID}
	slices.Sort(all)
	e.clock.add(61 * time.Second)
	v := e.turn()
	check(t, v.err)
	if got := read(e.fake.calls()); !slices.Equal(got, all) {
		t.Fatalf("first leader read %q", got)
	}
	// Node b takes over. The former leader's next turn changes nothing.
	must(e.db.ExecContext(ctx, `UPDATE cluster_leader SET epoch=2,node_id='b' WHERE id=1`))
	e.clock.add(time.Hour)
	before := make([]stored, len(rows))
	for i := range rows {
		before[i] = e.stored(jobs[i].ID, rows[i].ID)
	}
	v = e.turn()
	if !errors.Is(v.err, keep.ErrNotLeader) {
		t.Fatalf("former leader's turn: %v", v.err)
	}
	for i := range rows {
		if got := e.stored(jobs[i].ID, rows[i].ID); got.readAt != before[i].readAt || got.job.Revision != before[i].job.Revision {
			t.Fatalf("former leader changed row %d: %+v", i, got)
		}
	}
	e.fake.calls()
	for _, restart := range []bool{false, true} {
		st := e.base
		if restart {
			st = keep.NewStore(e.db, e.clock.now)
			st.SetDatabaseClock(e.clock.database)
			e.clock.add(time.Hour)
		}
		e.term(st, "b", 2)
		v = e.turn()
		check(t, v.err)
		calls := e.fake.calls()
		if calls[0] != "removals " {
			t.Fatalf("restart %v: the walk did not start over: %q", restart, calls)
		}
		if got := read(calls); !slices.Equal(got, all) {
			t.Fatalf("restart %v: new leader read %q", restart, got)
		}
		for i := range rows {
			if got := e.stored(jobs[i].ID, rows[i].ID); got.readAt <= must(e.base.DatabaseTime(ctx)).UnixMilli() {
				t.Fatalf("restart %v: row %d still due", restart, i)
			}
		}
	}
}

// Rule 5: no SQL lock is held while the debrid side reads a provider. The
// fake's removal page and every evidence read write the job and the row
// through another connection; a transaction the pass held on either would
// block that write (SQLite: the database; PostgreSQL: the row).
func TestReconcileNoLockAcrossProviderCalls(t *testing.T) {
	ctx := t.Context()
	runnerDB, other, _ := openCounted(t)
	clock := &fakeClock{at: epoch}
	base := keep.NewStore(runnerDB, clock.now)
	base.SetDatabaseClock(clock.database)
	must(other.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,1,'a',0)`))
	e := &turnEnv{t: t, db: other, clock: clock, base: base, fake: &reconFake{clock: clock}, steps: map[int64]int{}}
	e.term(base, "a", 1)
	var jobs []keep.Job
	for n := int64(1); n <= 2; n++ {
		j, _ := e.waitingAdd(n)
		jobs = append(jobs, j)
	}
	writes := 0
	e.fake.during = func(d keep.Dispatch) {
		guard, stop := context.WithTimeout(ctx, hang)
		defer stop()
		for _, j := range jobs {
			must(other.ExecContext(guard, `UPDATE keep_jobs SET updated_at=updated_at WHERE id=?`, j.ID))
		}
		must(other.ExecContext(guard, `UPDATE keep_dispatches SET updated_at=updated_at`))
		writes++
	}
	e.fake.answer = func(d keep.Dispatch, now time.Time) (keep.Settlement, error) {
		return keep.Settlement{Reading: keep.Reading{State: keep.ReadLookup, At: now, Item: keep.ItemTransfer, ItemID: "T1"}}, nil
	}
	clock.add(61 * time.Second)
	check(t, e.turn().err)
	if writes != 3 { // the removal page and two rows
		t.Fatalf("%d provider calls", writes)
	}
}

// Rule 4: the add a successor job waits behind closes in a pass, and the
// successor, whose step met the title's open add, runs again by its own
// bounded retry: a timed wait (never a passive park), which the runner
// wakes for, and its add is then accepted.
func TestReconcileSuccessorRunsAfterClose(t *testing.T) {
	ctx := t.Context()
	e := newTurnEnv(t)
	first, row := e.waitingAdd(1)
	next := must(e.w.store.SupersedeJob(ctx, must(e.base.Job(ctx, first.ID)), keep.JobRetry))
	var begun []error
	step := stepFunc(func(_ context.Context, j keep.Job) Result {
		_, err := e.w.store.BeginDispatch(ctx, keep.Dispatch{JobID: j.ID, KeepID: j.KeepID, TitleKey: j.TitleKey, Node: "a",
			ProviderID: "rd-1", ProviderKind: "realdebrid", AccountFP: "acct-1", CredentialFP: "cred", ContentKey: strings.Repeat("ab", 20),
			ReleaseID: "rel2", Purpose: "keep-new", ClaimID: "claim-next", InstallID: "install-1"})
		begun = append(begun, err)
		if err != nil {
			return Result{Err: err}
		}
		return Result{Verdict: AwaitingAdd}
	})
	turn := func() verdict {
		return e.w.turn(ctx, &e.started, func() Step { return step })
	}
	e.fake.answer = func(d keep.Dispatch, now time.Time) (keep.Settlement, error) {
		return keep.Settlement{Reading: keep.Reading{State: keep.ReadLookup, At: now, Item: keep.ItemAbsent}}, nil
	}
	v := turn()
	check(t, v.err)
	if len(begun) != 1 || !errors.Is(begun[0], keep.ErrTitleAddOpen) {
		t.Fatalf("successor's add: %v", begun)
	}
	// Turns to each next wake. While the predecessor's add is open the
	// successor's add is refused and it waits a timed retry, never a
	// passive park; once a pass closed it, the successor's next run, within
	// that bound, is accepted.
	var closed time.Time
	for i := 0; i < 40 && begun[len(begun)-1] != nil; i++ {
		waiting := must(e.base.Job(ctx, next.ID))
		now := must(e.base.DatabaseTime(ctx))
		if waiting.Status == keep.JobParked && (waiting.Park != "" || !waiting.WaitUntil.After(now) || waiting.WaitUntil.After(now.Add(30*time.Minute))) {
			t.Fatalf("successor waits %+v at %v", waiting, now)
		}
		if !v.again {
			e.clock.add(v.d.Next.Sub(v.d.Now))
		}
		v = turn()
		check(t, v.err)
		if open, _, _ := dispatchRow(t, e.db, row.ID); !open && closed.IsZero() {
			closed = must(e.base.DatabaseTime(ctx))
		}
	}
	last := begun[len(begun)-1]
	if closed.IsZero() || last != nil {
		t.Fatalf("predecessor closed at %v, successor's adds %v", closed, begun)
	}
	if took := must(e.base.DatabaseTime(ctx)).Sub(closed); took > 30*time.Minute {
		t.Fatalf("successor ran %v after the close", took)
	}
	for _, err := range begun[:len(begun)-1] {
		if !errors.Is(err, keep.ErrTitleAddOpen) {
			t.Fatalf("successor's adds %v", begun)
		}
	}
}

// The loop itself: with an open add whose account stays unreadable, the
// runner sleeps on one timer at the row's stored reading, runs the pass
// when it fires, and sleeps again until the next stored reading; the job,
// whose wait follows its row, is never run; and between timers it reads
// nothing.
func TestReconcileLoopSleeps(t *testing.T) {
	h := newHarness(t)
	f := &reconFake{clock: h.clock, answer: func(keep.Dispatch, time.Time) (keep.Settlement, error) {
		return keep.Settlement{Reading: keep.Reading{State: keep.ReadFailed}}, nil
	}}
	h.rec = f.reconcile()
	w := worker{store: h.s, node: "a"}
	j, d := claimedAdd(t, h.s, w, 1)
	uncertain := Result{Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptUncertain}}}
	check(t, w.run(t.Context(), j, stepFunc(func(context.Context, keep.Job) Result { return uncertain }), nil, nil))
	h.start()
	s := h.settle()
	for i := 0; i < 8; i++ {
		open, readAt, _ := dispatchRow(t, h.db, d.ID)
		if !open || !s.armed || s.deadline.UnixMilli() != readAt || readAt <= h.now().UnixMilli() {
			t.Fatalf("sleep %d: %+v, row open %v reads at %d (now %d)", i, s, open, readAt, h.now().UnixMilli())
		}
		f.calls()
		h.elapse(s)
		s = h.settle()
		if n := matching(f.calls(), "evidence "+d.ID); n != 1 {
			t.Fatalf("sleep %d: the row was read %d times", i, n)
		}
	}
	if h.visited(j.ID) != 0 {
		t.Fatal("the job ran while its row waits")
	}
	h.quiet(s)
}

// A store that fails the settlement leaves the due row due; the turn does
// not repeat at once but retries on the runner's failure timer (30 s,
// then 60 s), one pass each.
func TestReconcileStoreFailureRetries(t *testing.T) {
	h := newHarness(t)
	if h.hooks == nil {
		t.Skip("statement failures are injected on SQLite")
	}
	f := &reconFake{clock: h.clock, answer: func(keep.Dispatch, time.Time) (keep.Settlement, error) {
		return keep.Settlement{Reading: keep.Reading{State: keep.ReadFailed}}, nil
	}}
	h.rec = f.reconcile()
	h.step = func(context.Context, keep.Job) Result { return Result{Verdict: AwaitingAdd} }
	w := worker{store: h.s, node: "a"}
	j, d := claimedAdd(t, h.s, w, 1)
	uncertain := Result{Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptUncertain}}}
	check(t, w.run(t.Context(), j, stepFunc(func(context.Context, keep.Job) Result { return uncertain }), nil, nil))
	h.start()
	s := h.settle()
	h.failing("FROM keep_dispatches WHERE dispatch_id=?")
	f.calls()
	h.elapse(s)
	for i, want := range []time.Duration{retryFirst, 2 * retryFirst} {
		s = h.settle()
		if !s.armed || !s.deadline.IsZero() || s.wait != want {
			t.Fatalf("failure %d: slept %+v, want the %v retry", i, s, want)
		}
		if n := matching(f.calls(), "evidence "+d.ID); n != 1 {
			t.Fatalf("failure %d: the row was read %d times", i, n)
		}
		h.elapse(s)
	}
}

// A full page of rows of running jobs (left to their owners) does not hide
// a due row behind it: the pass reads on past them, settles that row, and
// the turn neither repeats nor leaves it due.
func TestReconcilePageSkipsRunningRows(t *testing.T) {
	ctx := t.Context()
	e := newTurnEnv(t)
	for n := int64(1); n <= pageSize; n++ {
		claimedAdd(t, e.w.store, e.w, n)
	}
	j, d := e.waitingAdd(pageSize + 1)
	e.started = true // the running jobs hold this term's live leases
	e.clock.add(61 * time.Second)
	v := e.turn()
	check(t, v.err)
	if n := matching(e.fake.calls(), "evidence "+d.ID); n != 1 || v.again {
		t.Fatalf("the row behind the page was read %d times; again %v", n, v.again)
	}
	if got := e.stored(j.ID, d.ID); got.readAt <= must(e.base.DatabaseTime(ctx)).UnixMilli() {
		t.Fatalf("the row behind the page is still due: %+v", got)
	}
}

// Leadership lost during a pass: the pass stops at the first write the
// fence refuses (nothing settled or deferred after it), the job walk does
// not run, and the turn ends the term. A row closed while the pass read its
// evidence is passed over without an error.
func TestReconcileMidPass(t *testing.T) {
	ctx := t.Context()
	t.Run("leadership lost", func(t *testing.T) {
		e := newTurnEnv(t)
		var rows []keep.Dispatch
		for n := int64(1); n <= 2; n++ {
			_, d := e.waitingAdd(n)
			rows = append(rows, d)
		}
		e.clock.add(61 * time.Second)
		e.fake.during = func(d keep.Dispatch) {
			if d.ID != "" {
				must(e.db.ExecContext(ctx, `UPDATE cluster_leader SET epoch=2,node_id='b' WHERE id=1`))
			}
		}
		before := []int64{}
		for _, d := range rows {
			_, at, _ := dispatchRow(t, e.db, d.ID)
			before = append(before, at)
		}
		v := e.turn()
		if !errors.Is(v.err, keep.ErrNotLeader) {
			t.Fatalf("turn: %v", v.err)
		}
		calls := e.fake.calls()
		if matching(calls, "evidence ") != 1 || matching(calls, "step ") != 0 {
			t.Fatalf("calls after the loss %q", calls)
		}
		for i, d := range rows {
			if _, at, _ := dispatchRow(t, e.db, d.ID); at != before[i] {
				t.Fatalf("row %d moved after the loss", i)
			}
		}
	})
	t.Run("row closed meanwhile", func(t *testing.T) {
		notes := recordWarnings(t)
		e := newTurnEnv(t)
		_, d := e.waitingAdd(1)
		e.clock.add(61 * time.Second)
		e.fake.answer = func(d keep.Dispatch, now time.Time) (keep.Settlement, error) {
			must(e.db.ExecContext(ctx, `DELETE FROM keep_dispatches WHERE dispatch_id=?`, d.ID))
			return keep.Settlement{Reading: keep.Reading{State: keep.ReadLookup, At: now, Item: keep.ItemAbsent}}, nil
		}
		notes.take()
		v := e.turn()
		if v.err != nil || v.again {
			t.Fatalf("turn: again %v err %v", v.again, v.err)
		}
		if open, _, _ := dispatchRow(t, e.db, d.ID); open || matching(notes.take(), "keep reconciliation") != 0 {
			t.Fatal("closed row not passed over quietly")
		}
	})
}

// A failed deadline read fails the turn with reconciliation on as without
// it: the runner's failure timer, not a repeat and not a sleep on a
// deadline it did not read.
func TestReconcileDeadlineReadFails(t *testing.T) {
	h := newHarness(t)
	if h.hooks == nil {
		t.Skip("statement failures are injected on SQLite")
	}
	f := &reconFake{clock: h.clock, answer: func(keep.Dispatch, time.Time) (keep.Settlement, error) {
		return keep.Settlement{Reading: keep.Reading{State: keep.ReadFailed}}, nil
	}}
	h.rec = f.reconcile()
	w := worker{store: h.s, node: "a"}
	j, d := claimedAdd(t, h.s, w, 1)
	uncertain := Result{Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptUncertain}}}
	check(t, w.run(t.Context(), j, stepFunc(func(context.Context, keep.Job) Result { return uncertain }), nil, nil))
	h.failing(deadlinesRead)
	h.start()
	s := h.settle()
	if !s.armed || !s.deadline.IsZero() || s.wait != retryFirst {
		t.Fatalf("slept %+v, want the %v retry", s, retryFirst)
	}
}

// A read of the open adds' deadline that keeps failing does not cost the
// runner its other deadlines: an unrelated job due after every failure
// retry is used up still runs at its stored time.
func TestReconcileDispatchDeadlineReadFails(t *testing.T) {
	h := newHarness(t)
	if h.hooks == nil {
		t.Skip("statement failures are injected on SQLite")
	}
	h.rec = (&reconFake{clock: h.clock}).reconcile()
	later := h.job(1, keep.Job{Status: keep.JobParked, WaitUntil: h.now().Add(3 * time.Hour)})
	due := time.UnixMilli(h.dueAt(later.ID).Int64)
	h.failing("SELECT d.read_at FROM keep_dispatches d")
	h.start()
	for i := 0; ; i++ {
		s := h.settle()
		if h.visited(later.ID) > 0 {
			break
		}
		if i > 15 || !s.armed || !s.deadline.IsZero() && !s.deadline.Equal(due) {
			t.Fatalf("sleep %d: %+v, want a retry or the job's deadline %v", i, s, due)
		}
		h.elapse(s)
	}
	if h.now().Before(due) {
		t.Fatalf("the job ran at %v, before its deadline %v", h.now(), due)
	}
}

// A failed removal page fails the turn after the dispatch pass ran, and
// the next turn asks for the same page again.
func TestReconcileRemovalPageFails(t *testing.T) {
	e := newTurnEnv(t)
	_, d := e.waitingAdd(1)
	e.clock.add(61 * time.Second)
	boom := errors.New("removal page failed")
	e.w.rs.after = "c5"
	e.w.rec.Removals = func(_ context.Context, _ func(context.Context) (time.Time, error), after string, _ int, _ debrid.KeepRemovalFence) (debrid.KeepRemovalPage, error) {
		e.fake.note("removals " + after)
		return debrid.KeepRemovalPage{Next: "c9", NextAt: e.clock.now()}, boom
	}
	e.fake.calls()
	v := e.turn()
	if !errors.Is(v.err, boom) {
		t.Fatalf("turn: %v", v.err)
	}
	calls := e.fake.calls()
	if matching(calls, "evidence "+d.ID) != 1 {
		t.Fatalf("calls %q, want the dispatch pass", calls)
	}
	e.turn()
	if calls := e.fake.calls(); matching(calls, "removals c5") != 1 {
		t.Fatalf("calls %q, want the same page again", calls)
	}
}

// A failed due-dispatch page fails the turn: the runner arms its failure
// timer instead of sleeping as if every open add were settled.
func TestReconcileDuePageFails(t *testing.T) {
	h := newHarness(t)
	if h.hooks == nil {
		t.Skip("statement failures are injected on SQLite")
	}
	h.rec = (&reconFake{clock: h.clock}).reconcile()
	h.failing("SELECT id,read_at,")
	h.start()
	if s := h.settle(); !s.armed || !s.deadline.IsZero() || s.wait != retryFirst {
		t.Fatalf("slept %+v, want the %v retry", s, retryFirst)
	}
}

// A seam with removals only runs the removal walk and leaves open adds
// and their deadline alone.
func TestReconcileRemovalsOnly(t *testing.T) {
	e := newTurnEnv(t)
	j, d := e.waitingAdd(1)
	before := e.stored(j.ID, d.ID)
	e.w.rec.Evidence = nil
	e.clock.add(61 * time.Second)
	e.fake.calls()
	v := e.turn()
	if v.err != nil {
		t.Fatalf("turn: %v", v.err)
	}
	calls := e.fake.calls()
	if matching(calls, "removals ") != 1 || matching(calls, "pass") != 0 || matching(calls, "evidence ") != 0 {
		t.Fatalf("calls %q", calls)
	}
	if after := e.stored(j.ID, d.ID); after.readAt != before.readAt {
		t.Fatalf("row moved without evidence: %+v -> %+v", before, after)
	}
}

func TestSelectionStopReportedOnEntry(t *testing.T) {
	notes := recordWarnings(t)
	e := newTurnEnv(t)
	j, d := e.waitingAdd(1)
	e.fake.answer = func(d keep.Dispatch, now time.Time) (keep.Settlement, error) {
		return keep.Settlement{Reading: keep.Reading{State: keep.ReadLookup, At: now, Item: keep.ItemSelect, ItemID: "item"}}, nil
	}
	for range 2 {
		e.clock.add(time.Hour)
		check(t, e.turn().err)
		if got := must(e.base.Job(t.Context(), j.ID)); got.Park != keep.ParkEvidence || got.Adds != 1 || e.steps[j.ID] != 0 {
			t.Fatal(got)
		}
	}
	if got := notes.take(); matching(got, d.ID, "creation not confirmed") != 1 {
		t.Fatal(got)
	}
}
