package runner

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// These tests drive Runner.Run through its seams: the one timer it arms is
// a channel the test fires, and the loop names each store call it makes.
// On SQLite every statement is also counted at the database driver, so a
// read the seams do not name still shows. No test waits on elapsed time;
// hang guards only end a stuck test. TestIdleOverVirtualHours runs the
// loop with no seams at all under a fake clock.

const hang = 30 * time.Second

// sleep is one time the loop blocked: on a timer (armed) or with none.
type sleep struct {
	armed    bool
	deadline time.Time // database clock; zero for a local retry delay
	wait     time.Duration
	reads    int   // store calls named before it
	queries  int64 // statements counted at the driver before it
	pending  bool  // a wake had already arrived: it runs again at once
}

// leader is a Solo cluster whose leadership the test takes and gives back.
type leader struct {
	*cluster.Solo
	mu      sync.Mutex
	leading bool
	changed chan struct{}
	ends    atomic.Int32 // terms ended
}

func newLeader() *leader {
	return &leader{
		Solo:    cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "a"}}, nil),
		leading: true,
		changed: make(chan struct{}),
	}
}

func (c *leader) set(v bool) {
	c.mu.Lock()
	c.leading = v
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
}

func (c *leader) state() (bool, <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.leading, c.changed
}

func (c *leader) RunAsLeader(ctx context.Context, _ string, fn func(context.Context)) {
	for ctx.Err() == nil {
		leading, changed := c.state()
		if !leading {
			select {
			case <-ctx.Done():
			case <-changed:
			}
			continue
		}
		term, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { fn(term); close(done) }()
		for leading && ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case <-changed:
				leading, changed = c.state()
			}
		}
		cancel()
		<-done
		c.ends.Add(1)
	}
}

// cycle ends the current term and starts a new one.
func (c *leader) cycle(t *testing.T) {
	t.Helper()
	n := c.ends.Load()
	c.set(false)
	deadline := time.Now().Add(hang)
	for c.ends.Load() == n {
		if time.Now().After(deadline) {
			t.Fatal("term did not end")
		}
		time.Sleep(time.Millisecond)
	}
	c.set(true)
}

type harness struct {
	t       *testing.T
	db      *sql.DB     // the test's own handle: its statements are not counted
	hooks   *dbHooks    // the runner's statements at the driver; nil on PostgreSQL
	s       *keep.Store // the runner's store, on the counted handle
	view    *keep.Store // the test's reads, on db
	other   *keep.Store // another node's store: its writes send no wake
	c       *leader
	cl      cluster.Cluster // replaces c when set
	mu      sync.Mutex
	reads   []string
	slept   chan sleep
	timer   chan time.Time
	armed   *sleep
	step    func(context.Context, keep.Job) Result
	rec     *Reconcile // the runner's reconciliation, when set
	visits  map[int64]int
	onIdle  func()
	onRead  func(n int)   // called with the count after each named call
	onSleep func(s sleep) // called on the loop's goroutine as it goes to sleep
	onStop  func()        // called on the loop's goroutine as it leaves an armed sleep
	clock   *fakeClock
	cancel  context.CancelFunc
	done    chan struct{}
}

func newHarness(t *testing.T) *harness {
	counted, db, hooks := openCounted(t)
	h := &harness{t: t, db: db, hooks: hooks, s: keep.NewStore(counted, nil), view: keep.NewStore(db, nil), other: keep.NewStore(db, nil), c: newLeader(),
		slept: make(chan sleep, 256), visits: map[int64]int{}, clock: &fakeClock{at: epoch}}
	for _, s := range []*keep.Store{h.s, h.view, h.other} {
		s.SetDatabaseClock(h.clock.database)
	}
	h.step = func(context.Context, keep.Job) Result { return Result{Verdict: Matched} }
	return h
}

// epoch is where every test's clock starts.
var epoch = time.UnixMilli(1_900_000_000_000)

// fakeClock is a test's database clock and the runner's local clock: no
// test depends on real time passing, or on its not passing. The database
// clock is skew ahead of the local one.
type fakeClock struct {
	mu   sync.Mutex
	at   time.Time
	skew time.Duration
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

func (c *fakeClock) database(context.Context) (time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at.Add(c.skew), nil
}

// ahead moves the database clock alone by d; a negative d moves the local
// clock alone by -d.
func (c *fakeClock) ahead(d time.Duration) {
	c.mu.Lock()
	if d < 0 {
		c.at = c.at.Add(-d)
	}
	c.skew += d
	c.mu.Unlock()
}

// countingDriver counts every statement its connections run, per database
// file: direct queries and executions, and each execution of a prepared
// statement. A test can also make chosen statements fail.
type countingDriver struct{ base driver.Driver }

var (
	countingOnce sync.Once
	counters     sync.Map // DSN to *dbHooks
)

// dbHooks is one database file's statement count and failure hook.
type dbHooks struct {
	n    atomic.Int64
	fail atomic.Pointer[func(query string) error]
}

// run counts a statement and returns the error the test injects for it.
func (h *dbHooks) run(q string) error {
	h.n.Add(1)
	if f := h.fail.Load(); f != nil {
		return (*f)(q)
	}
	return nil
}

func (d countingDriver) Open(name string) (driver.Conn, error) {
	c, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	h, _ := counters.Load(name)
	return &countingConn{Conn: c, h: h.(*dbHooks)}, nil
}

type countingConn struct {
	driver.Conn
	h *dbHooks
}

func (c *countingConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		if err := c.h.run(q); err != nil {
			return nil, err
		}
		return qc.QueryContext(ctx, q, args)
	}
	return nil, driver.ErrSkip
}

func (c *countingConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if ec, ok := c.Conn.(driver.ExecerContext); ok {
		if err := c.h.run(q); err != nil {
			return nil, err
		}
		return ec.ExecContext(ctx, q, args)
	}
	return nil, driver.ErrSkip
}

func (c *countingConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	var st driver.Stmt
	var err error
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		st, err = pc.PrepareContext(ctx, q)
	} else {
		st, err = c.Conn.Prepare(q)
	}
	if err != nil {
		return nil, err
	}
	return &countingStmt{Stmt: st, h: c.h, q: q}, nil
}

func (c *countingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if b, ok := c.Conn.(driver.ConnBeginTx); ok {
		return b.BeginTx(ctx, opts)
	}
	return c.Conn.Begin() //nolint:staticcheck // the base driver's fallback
}

func (c *countingConn) CheckNamedValue(v *driver.NamedValue) error {
	if nc, ok := c.Conn.(driver.NamedValueChecker); ok {
		return nc.CheckNamedValue(v)
	}
	return driver.ErrSkip
}

// countingStmt counts each execution of a prepared statement.
type countingStmt struct {
	driver.Stmt
	h *dbHooks
	q string
}

func (s *countingStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := s.h.run(s.q); err != nil {
		return nil, err
	}
	if ec, ok := s.Stmt.(driver.StmtExecContext); ok {
		return ec.ExecContext(ctx, args)
	}
	return nil, errors.New("counting driver: statement without ExecContext")
}

func (s *countingStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := s.h.run(s.q); err != nil {
		return nil, err
	}
	if qc, ok := s.Stmt.(driver.StmtQueryContext); ok {
		return qc.QueryContext(ctx, args)
	}
	return nil, errors.New("counting driver: statement without QueryContext")
}

func (s *countingStmt) CheckNamedValue(v *driver.NamedValue) error {
	if nc, ok := s.Stmt.(driver.NamedValueChecker); ok {
		return nc.CheckNamedValue(v)
	}
	return driver.ErrSkip
}

// openCounted opens a migrated SQLite file twice through countingDriver:
// a handle whose statements it returns the count of, and one for the
// test's own statements. On PostgreSQL both are one store.OpenTest
// database and nothing is counted.
func openCounted(t *testing.T) (counted, plain *sql.DB, hooks *dbHooks) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		db := store.OpenTest(t)
		return db, db, nil
	}
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "keep.db")
	base := must(store.OpenPath(ctx, path))
	drv := base.Driver()
	check(t, base.Close())
	countingOnce.Do(func() { sql.Register("keep_counting", countingDriver{base: drv}) })
	open := func(dsn string) (*sql.DB, *dbHooks) {
		n := new(dbHooks)
		counters.Store(dsn, n)
		db := must(sql.Open("keep_counting", dsn))
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		var fk int
		check(t, db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk))
		if fk != 1 {
			t.Fatal("foreign keys are off")
		}
		return db, n
	}
	dsn := "file:" + path + "?_txlock=immediate&_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)"
	counted, hooks = open(dsn)
	plain, _ = open(dsn + "&mode=rw")
	hooks.n.Store(0)
	return counted, plain, hooks
}

func (h *harness) start() {
	var c cluster.Cluster = h.c
	if h.cl != nil {
		c = h.cl
	}
	r := Runner{Store: h.s, Cluster: c, Reconcile: h.rec, NewPass: func(*keep.Store) Step {
		return stepFunc(func(ctx context.Context, j keep.Job) Result {
			h.mu.Lock()
			h.visits[j.ID]++
			step := h.step
			h.mu.Unlock()
			return step(ctx, j)
		})
	}}
	r.seams = &seams{
		now: h.clock.now,
		read: func(name string) {
			h.mu.Lock()
			h.reads = append(h.reads, name)
			n, f := len(h.reads), h.onRead
			h.mu.Unlock()
			if f != nil {
				f(n)
			}
		},
		arm: func(deadline time.Time, wait time.Duration) (<-chan time.Time, func() bool) {
			ch := make(chan time.Time, 1)
			h.mu.Lock()
			h.timer, h.armed = ch, &sleep{armed: true, deadline: deadline, wait: wait}
			h.mu.Unlock()
			return ch, func() bool {
				h.mu.Lock()
				f := h.onStop
				h.mu.Unlock()
				if f != nil {
					f()
				}
				return true
			}
		},
		asleep: func(pending func() bool) {
			h.mu.Lock()
			s := sleep{}
			if h.armed != nil {
				s = *h.armed
			}
			h.armed = nil
			f := h.onIdle
			if s.armed || pending() {
				f = nil
			} else {
				h.onIdle = nil
			}
			h.mu.Unlock()
			if f != nil {
				f() // a commit and wake between the last read and the sleep
			}
			h.mu.Lock()
			s.reads, s.queries, s.pending = len(h.reads), h.count(), pending()
			g := h.onSleep
			h.mu.Unlock()
			if g != nil {
				g(s)
			}
			h.slept <- s
		},
	}
	ctx, cancel := context.WithCancel(h.t.Context())
	h.cancel, h.done = cancel, make(chan struct{})
	go func() { r.Run(ctx); close(h.done) }()
	h.t.Cleanup(h.stop)
}

func (h *harness) count() int64 {
	if h.hooks == nil {
		return 0
	}
	return h.hooks.n.Load()
}

// stop ends Run.
func (h *harness) stop() {
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(hang):
		h.t.Fatal("runner did not stop")
	}
}

// settle returns the loop's next sleep with no wake pending: the state it
// keeps until the next wake or its timer.
func (h *harness) settle() sleep {
	h.t.Helper()
	for {
		select {
		case s := <-h.slept:
			if !s.pending {
				return s
			}
		case <-h.done:
			h.t.Fatal("runner stopped")
			return sleep{}
		case <-time.After(hang):
			h.mu.Lock()
			reads := h.reads[max(0, len(h.reads)-12):]
			h.mu.Unlock()
			h.t.Fatalf("runner did not settle; last calls %v", reads)
			return sleep{}
		}
	}
}

// idle asserts the loop settled with no timer.
func (h *harness) idle() sleep {
	h.t.Helper()
	s := h.settle()
	if s.armed {
		h.t.Fatalf("armed a timer for %v (deadline %v), want none", s.wait, s.deadline)
	}
	return s
}

// quiet stops the runner and asserts that after the sleep s it made no
// store call, ran no statement and did not sleep again.
func (h *harness) quiet(s sleep) {
	h.t.Helper()
	h.stop()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.reads) != s.reads {
		h.t.Fatalf("read %v while asleep", h.reads[s.reads:])
	}
	if n := h.count(); n != s.queries {
		h.t.Fatalf("%d statements while asleep", n-s.queries)
	}
	select {
	case extra := <-h.slept:
		h.t.Fatalf("slept again without a wake: %+v", extra)
	default:
	}
}

func (h *harness) readsSince(s sleep) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.reads[s.reads:])
}

// elapse moves the clocks on by the wait of sleep s, then fires its timer.
func (h *harness) elapse(s sleep) {
	h.clock.add(s.wait)
	h.fire()
}

// failing makes every statement whose text contains one of parts fail.
func (h *harness) failing(parts ...string) {
	fail := func(q string) error {
		for _, p := range parts {
			if strings.Contains(q, p) {
				return errors.New("disk I/O error")
			}
		}
		return nil
	}
	h.hooks.fail.Store(&fail)
}

// The statements a failing store test breaks: the due page and the
// deadline read.
const (
	duePage       = "SELECT id,keep_id,revision,due_at FROM keep_jobs"
	deadlinesRead = "WITH c(now,w,r)"
)

func (h *harness) fire() {
	h.mu.Lock()
	ch := h.timer
	h.mu.Unlock()
	ch <- time.Time{}
}

func (h *harness) visited(id int64) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.visits[id]
}

func (h *harness) now() time.Time { return must(h.s.DatabaseTime(h.t.Context())) }

// job commits a keep and its job together and wakes once, as a Keep press.
func (h *harness) job(n int64, j keep.Job) keep.Job {
	ctx := h.t.Context()
	tx := must(h.db.BeginTx(ctx, nil))
	defer tx.Rollback()
	in := h.s.WithTx(tx)
	j.KeepID, j.Kind = must(in.Add(ctx, keep.Keep{TitleKey: core.MovieKey(n)}, reason)).ID, keep.JobAdd
	j = must(in.AddJob(ctx, j))
	check(h.t, tx.Commit())
	h.s.Changed(ctx)
	return j
}

func (h *harness) dueAt(id int64) sql.NullInt64 {
	var due sql.NullInt64
	check(h.t, h.db.QueryRowContext(h.t.Context(), `SELECT due_at FROM keep_jobs WHERE id=?`, id).Scan(&due))
	return due
}

// cooldown is a step error with a stored deadline a day away.
func (h *harness) cooldown() error {
	return &core.SourceCooldownError{Until: h.now().Add(24 * time.Hour), Cause: core.ErrSourceUnavailable}
}

// bindAll publishes a binding to a held release for the job, as a match.
func bindAll(_ context.Context, j keep.Job) Result {
	return Result{Verdict: Matched, Publish: func(ctx context.Context, s *keep.Store, cur keep.Job) error {
		h := keep.Hold{ReleaseID: "r" + strconv.FormatInt(cur.ID, 10), Name: "r", Protocol: "torrent", ContentKey: "c" + strconv.FormatInt(cur.ID, 10)}
		r := keep.Route{ProviderID: "p", AccountFP: "a", ItemID: strconv.FormatInt(cur.ID, 10), Origin: keep.OriginMatched, Status: keep.RoutePresent}
		return s.Publish(ctx, cur, h, r, keep.Binding{BoundBy: keep.BoundByMatch})
	}}
}

const pick = `{"v":1,"source":"index","release":"wanted"}`

// Idle: with nothing due the loop arms no timer, runs no statement and
// calls no step once it has settled, whatever the stored work.
func TestIdleWhenNothingIsDue(t *testing.T) {
	for _, tc := range []struct {
		name  string
		seed  func(*harness) []keep.Job
		step  func(context.Context, keep.Job) Result
		steps int
		park  string // the park class each job ends in
		bound bool   // each title ends bound
	}{
		{"empty", func(*harness) []keep.Job { return nil }, nil, 0, "", false},
		{"all bound, nothing scheduled", func(h *harness) []keep.Job {
			return []keep.Job{h.job(1, keep.Job{}), h.job(2, keep.Job{})}
		}, bindAll, 1, "", true},
		{"finished history", func(h *harness) []keep.Job {
			return []keep.Job{h.job(1, keep.Job{Status: keep.JobDone}), h.job(2, keep.Job{Status: keep.JobFailed}), h.job(3, keep.Job{Status: keep.JobCancelled})}
		}, nil, 0, "", false},
		{"evidence wait", func(h *harness) []keep.Job {
			return []keep.Job{h.job(1, keep.Job{Status: keep.JobParked, WaitUntil: keep.Passive, Park: keep.ParkEvidence, Reason: keep.ReasonUnverified})}
		}, nil, 0, keep.ParkEvidence, false},
		{"waiting for evidence after a pass", func(h *harness) []keep.Job {
			return []keep.Job{h.job(1, keep.Job{})}
		}, func(context.Context, keep.Job) Result { return Result{Verdict: Unverified} }, 1, keep.ParkEvidence, false},
		{"picked, waiting for evidence", func(h *harness) []keep.Job {
			return []keep.Job{h.job(1, keep.Job{Reason: keep.ReasonPicked, ResumeRelease: pick})}
		}, func(context.Context, keep.Job) Result { return Result{Verdict: Unverified} }, 1, keep.ParkEvidence, false},
		{"permanent error", func(h *harness) []keep.Job {
			return []keep.Job{h.job(1, keep.Job{})}
		}, func(context.Context, keep.Job) Result { return Result{Err: Permanent(core.ErrNotFound)} }, 1, keep.ParkPermanent, false},
		{"invalid pick", func(h *harness) []keep.Job {
			return []keep.Job{h.job(1, keep.Job{Reason: keep.ReasonPicked, ResumeRelease: `{"v":1}`})}
		}, func(context.Context, keep.Job) Result { return Result{Err: Permanent(core.ErrSourceUnavailable)} }, 1, keep.ParkPermanent, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			jobs := tc.seed(h)
			if tc.step != nil {
				h.step = tc.step
			}
			h.start()
			s := h.idle()
			for _, j := range jobs {
				if got := h.visited(j.ID); got != tc.steps {
					t.Fatalf("job %d stepped %d times, want %d", j.ID, got, tc.steps)
				}
				if due := h.dueAt(j.ID); due.Valid {
					t.Fatalf("job %d still has a deadline %v", j.ID, due)
				}
				got := must(h.view.Job(t.Context(), j.ID))
				if got.Park != tc.park || j.Reason == keep.ReasonPicked && got.Reason != keep.ReasonPicked {
					t.Fatalf("job %d ended %+v", j.ID, got)
				}
				if tc.bound {
					if b := must(h.view.Bindings(t.Context(), j.KeepID))[0]; b.HoldID == 0 {
						t.Fatalf("job %d left its title unbound", j.ID)
					}
				}
			}
			h.quiet(s)
		})
	}
}

// One future job: exactly one timer, at its stored deadline, and no read
// until it fires. Earlier work interrupts the sleep; an early fire re-arms
// the same deadline; removing the work disarms it.
func TestOneDeadline(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	waiting := h.job(1, keep.Job{Status: keep.JobParked, WaitUntil: h.now().Add(time.Hour)})
	stored := time.UnixMilli(h.dueAt(waiting.ID).Int64)
	h.start()
	s := h.settle()
	if !s.armed || !s.deadline.Equal(stored) {
		t.Fatalf("slept %+v, want a timer at %v", s, stored)
	}

	// Earlier work wakes the loop at once; the wait stays armed after it.
	early := h.job(2, keep.Job{})
	s = h.settle()
	if h.visited(early.ID) != 1 || h.visited(waiting.ID) != 0 || !s.armed || !s.deadline.Equal(stored) {
		t.Fatalf("after new work: visits %v, slept %+v", h.visits, s)
	}

	// A timer that fires before the deadline finds nothing due and sleeps
	// until the same deadline.
	h.fire()
	s2 := h.settle()
	if h.visited(waiting.ID) != 0 || !s2.armed || !s2.deadline.Equal(stored) || s2.wait != time.Hour {
		t.Fatalf("early fire ran %d and slept %+v", h.visited(waiting.ID), s2)
	}

	// At the deadline the job runs.
	h.elapse(s2)
	h.idle()
	if h.visited(waiting.ID) != 1 {
		t.Fatal("due job not run at its deadline")
	}

	// Removing the only future work disarms the timer.
	later := h.job(3, keep.Job{Status: keep.JobParked, WaitUntil: h.now().Add(time.Hour)})
	if s = h.settle(); !s.armed {
		t.Fatalf("no timer for new future work: %+v", s)
	}
	must(h.s.RemoveReason(ctx, later.KeepID, reason))
	h.quiet(h.idle())
}

// Several pages drain on one wake; a failing job neither stops the pass nor
// starves the ones after it, and it waits on its stored future deadline.
func TestDrainOnOneWake(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	h.start()
	h.idle()
	failing := map[int64]bool{}
	cooldown := h.cooldown()
	h.mu.Lock()
	h.step = func(_ context.Context, j keep.Job) Result {
		if failing[j.ID] {
			return Result{Err: cooldown}
		}
		return Result{Verdict: Matched}
	}
	h.mu.Unlock()
	tx := must(h.db.BeginTx(ctx, nil))
	in := h.s.WithTx(tx)
	var jobs []keep.Job
	for n := range int64(2*pageSize + 3) {
		k := must(in.Add(ctx, keep.Keep{TitleKey: core.MovieKey(n + 1)}, reason))
		jobs = append(jobs, must(in.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})))
	}
	h.mu.Lock()
	failing[jobs[0].ID], failing[jobs[pageSize].ID] = true, true
	h.mu.Unlock()
	check(t, tx.Commit())
	h.s.Changed(ctx) // one wake for the whole batch
	s := h.settle()
	for _, j := range jobs {
		if n := h.visited(j.ID); n != 1 {
			t.Fatalf("job %d visited %d times", j.ID, n)
		}
	}
	until := cooldown.(*core.SourceCooldownError).Until
	for _, id := range []int64{jobs[0].ID, jobs[pageSize].ID} {
		if f := must(h.view.Job(ctx, id)); f.Status != keep.JobParked || h.dueAt(id).Int64 != until.UnixMilli() {
			t.Fatalf("failed job %+v due %v", f, h.dueAt(id))
		}
	}
	if !s.armed || !s.deadline.Equal(time.UnixMilli(until.UnixMilli())) {
		t.Fatalf("slept %+v, want the stored retry %v", s, until)
	}
	h.quiet(s)
}

// A wake during work or just before the loop sleeps is not lost.
func TestWakeDuringWorkAndBeforeSleep(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	release, started := make(chan struct{}), make(chan struct{})
	busy := h.job(1, keep.Job{})
	h.step = func(_ context.Context, j keep.Job) Result {
		if j.ID == busy.ID {
			close(started)
			<-release
		}
		return Result{Verdict: Matched}
	}
	h.start()
	<-started
	during := h.job(2, keep.Job{}) // created after the pass took its snapshot
	close(release)
	h.idle()
	if h.visited(during.ID) != 1 {
		t.Fatal("work created during a pass was left for a timer")
	}

	// Commit and wake between the last read and the sleep.
	var late keep.Job
	h.mu.Lock()
	h.onIdle = func() { late = h.job(3, keep.Job{}) }
	h.mu.Unlock()
	h.s.Changed(ctx)
	s := h.idle()
	if h.visited(late.ID) != 1 {
		t.Fatal("a wake just before sleeping was lost")
	}
	h.quiet(s)
}

// Another node's change arrives as a bus event; a missed one is recovered
// when the bus resynchronises. This is the bus contract on one process;
// TestWakeFromAnotherPostgresNode runs it on two.
func TestWakeFromAnotherNode(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	h.start()
	h.idle()
	add := func(n int64) keep.Job {
		k := must(h.other.Add(ctx, keep.Keep{TitleKey: core.MovieKey(n)}, reason))
		return must(h.other.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
	}
	remote := add(1)
	check(t, h.c.Publish(ctx, Topic, nil))
	h.idle()
	if h.visited(remote.ID) != 1 {
		t.Fatal("remote change not run")
	}
	missed := add(2) // its notification never arrives
	if h.visited(missed.ID) != 0 {
		t.Fatal("ran without a wake")
	}
	check(t, h.c.Publish(ctx, cluster.TopicResync, nil))
	s := h.idle()
	if h.visited(missed.ID) != 1 {
		t.Fatal("resync did not recover the missed change")
	}
	h.quiet(s)
}

// Losing leadership cancels the running step and joins it; nothing is read
// while another node leads; regaining it recovers this node's lease and
// gives a permanently parked job one new attempt.
func TestLeadershipChange(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("the PostgreSQL driver talks over the network, outside the test bubble")
	}
	// In a bubble, synctest.Wait shows that a wake while following leads
	// to no read, rather than checking before the loop could react.
	synctest.Test(t, leadershipChange)
}

func leadershipChange(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	started, stopped := make(chan keep.Job, 4), make(chan struct{}, 4)
	parked := h.job(1, keep.Job{}) // visited first, parks
	running := h.job(2, keep.Job{})
	var regained atomic.Bool
	h.step = func(ctx context.Context, j keep.Job) Result {
		if j.ID == parked.ID {
			return Result{Err: Permanent(core.ErrNotFound)}
		}
		if regained.Load() {
			return Result{Verdict: Matched}
		}
		started <- j
		<-ctx.Done()
		stopped <- struct{}{}
		return Result{Verdict: Matched}
	}
	h.start()
	<-started
	h.c.set(false)
	<-stopped
	if got := must(h.view.Job(ctx, running.ID)); got.Status != keep.JobRunning || got.OwnerNode != "a" {
		t.Fatal("lost leadership but the lease changed", got)
	}
	h.mu.Lock()
	n, q := len(h.reads), h.count()
	h.mu.Unlock()
	check(t, h.c.Publish(ctx, Topic, nil)) // a wake while following
	synctest.Wait()
	regained.Store(true)
	h.mu.Lock()
	if len(h.reads) != n || h.count() != q {
		t.Fatalf("read %v while not leading", h.reads[n:])
	}
	h.mu.Unlock()
	if p := must(h.view.Job(ctx, parked.ID)); p.Status != keep.JobParked || p.Park != keep.ParkPermanent || h.dueAt(p.ID).Valid {
		t.Fatal("permanent error did not park", p)
	}
	visitsBefore := h.visited(parked.ID)
	h.c.set(true)
	h.idle()
	if got := must(h.view.Job(ctx, running.ID)); got.Status != keep.JobDone {
		t.Fatal("own lease not recovered on regaining leadership", got)
	}
	if visitsBefore != 1 || h.visited(parked.ID) != 2 {
		t.Fatalf("parked job visits %d then %d, want one more after the new term", visitsBefore, h.visited(parked.ID))
	}
}

// Another node's expired lease is recovered at its deadline, not polled.
func TestExpiredForeignLease(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	lease := h.now().Add(time.Hour)
	foreign := h.job(1, keep.Job{Status: keep.JobRunning, OwnerNode: "b", LeaseUntil: lease})
	h.start()
	s := h.settle()
	if !s.armed || !s.deadline.Equal(time.UnixMilli(lease.UnixMilli())) {
		t.Fatalf("slept %+v, want the lease deadline %v", s, lease)
	}
	must(h.db.ExecContext(ctx, `UPDATE keep_jobs SET lease_until=1 WHERE id=?`, foreign.ID)) // it expired
	h.fire()
	h.quiet(h.idle())
	if h.visited(foreign.ID) != 1 || must(h.view.Job(ctx, foreign.ID)).Status != keep.JobDone {
		t.Fatal("expired lease not recovered and run")
	}
}

// Unkeep during a blocked step cancels it through a wake, and the loop
// returns to idle.
func TestUnkeepCancelsBlockedStep(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	started, cancelled := make(chan struct{}), make(chan struct{})
	j := h.job(1, keep.Job{})
	h.step = func(ctx context.Context, _ keep.Job) Result {
		close(started)
		<-ctx.Done()
		close(cancelled)
		return Result{Verdict: Matched}
	}
	h.start()
	<-started
	must(h.s.RemoveReason(ctx, j.KeepID, reason))
	select {
	case <-cancelled:
	case <-time.After(hang):
		t.Fatal("step not cancelled by Unkeep")
	}
	// The wake's lease check ended it, not the step's lease renewal.
	if !slices.Contains(h.readsSince(sleep{}), "lease-check") {
		t.Fatalf("step ended without a lease check; calls %v", h.readsSince(sleep{}))
	}
	h.quiet(h.idle())
}

// Shutdown joins the running step before Run returns and publishes nothing
// the step returned late.
func TestShutdownJoinsStep(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	started := make(chan struct{})
	var mu sync.Mutex
	var order []string
	j := h.job(1, keep.Job{})
	h.step = func(ctx context.Context, _ keep.Job) Result {
		close(started)
		<-ctx.Done()
		mu.Lock()
		order = append(order, "step returned")
		mu.Unlock()
		return Result{Verdict: Matched, Publish: func(context.Context, *keep.Store, keep.Job) error {
			mu.Lock()
			order = append(order, "published")
			mu.Unlock()
			return nil
		}}
	}
	h.start()
	<-started
	h.stop()
	mu.Lock()
	order = append(order, "run returned")
	got := fmt.Sprint(order)
	mu.Unlock()
	if got != "[step returned run returned]" {
		t.Fatal(got)
	}
	if s := must(h.view.Job(ctx, j.ID)); s.Status != keep.JobRunning {
		t.Fatal("shutdown changed the job", s)
	}
}

// A transient failure waits on its stored future deadline. A row that says
// due but that no claim accepts is taken out of what is due: it gets the
// deadline its own wait states, and the loop sleeps until then with no
// retry.
func TestTransientAndStuck(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	cooldown := h.cooldown()
	h.step = func(context.Context, keep.Job) Result { return Result{Err: cooldown} }
	j := h.job(1, keep.Job{})
	h.start()
	s := h.settle()
	saved := must(h.view.Job(ctx, j.ID))
	stored := h.dueAt(j.ID).Int64
	if !s.armed || saved.Status != keep.JobParked || !s.deadline.Equal(time.UnixMilli(stored)) || !s.deadline.After(saved.UpdatedAt) {
		t.Fatalf("slept %+v for %+v", s, saved)
	}

	must(h.db.ExecContext(ctx, `UPDATE keep_jobs SET due_at=0 WHERE id=?`, j.ID))
	h.fire()
	s = h.settle()
	if reads := h.readsSince(sleep{reads: s.reads}); h.dueAt(j.ID).Int64 != stored || !s.armed || !s.deadline.Equal(time.UnixMilli(stored)) || h.visited(j.ID) != 1 {
		t.Fatalf("slept %+v with due_at %v after %v, want the stored deadline back", s, h.dueAt(j.ID), reads)
	}
	h.quiet(s)
}

// Errors are a finite sequence: a store that keeps failing is retried after
// 30 s, doubling, seven times, and then the loop has no timer. A wake starts
// a new sequence.
func TestFailingStoreEndsTimerless(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parts []string
	}{
		{"store", []string{duePage, deadlinesRead}},
		// The recoveries lock the running jobs first, also when none runs.
		{"recovery", []string{"SELECT id FROM keep_jobs WHERE status='running'"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if h.hooks == nil {
				t.Skip("the failing statements are injected at the SQLite driver")
			}
			h.job(1, keep.Job{})
			h.failing(tc.parts...)
			h.start()
			want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute}
			for round := range 2 {
				var got []time.Duration
				for {
					s := h.settle()
					if !s.armed {
						break
					}
					if !s.deadline.IsZero() {
						t.Fatalf("slept until %v with no deadline read", s.deadline)
					}
					got = append(got, s.wait)
					if len(got) > len(want) {
						t.Fatalf("round %d: retries %v, want %v then none", round, got, want)
					}
					h.elapse(s)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("round %d: retries %v, want %v then none", round, got, want)
				}
				if round == 0 {
					h.s.Changed(t.Context())
				}
			}
			h.quiet(sleep{reads: len(h.reads), queries: h.count()})
		})
	}
}

// A failed turn never sleeps past the earliest deadline the term last read,
// measured when it goes to sleep: not after a wake that did not read it
// again, and not after a slow failed turn.
func TestErrorKeepsKnownDeadline(t *testing.T) {
	for _, tc := range []struct {
		name string
		slow time.Duration // how long the failing turn takes
		want []time.Duration
	}{
		{"after a wake", 0, []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 150 * time.Second}},
		{"after a slow turn", 9*time.Minute + 50*time.Second, []time.Duration{10 * time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if h.hooks == nil {
				t.Skip("the failing statements are injected at the SQLite driver")
			}
			later := h.job(1, keep.Job{Status: keep.JobParked, WaitUntil: h.now().Add(10 * time.Minute)})
			due := time.UnixMilli(h.dueAt(later.ID).Int64)
			h.start()
			if s := h.settle(); !s.deadline.Equal(due) {
				t.Fatalf("slept %+v, want the stored deadline", s)
			}
			// From now on every turn fails before it can read a deadline.
			slow := tc.slow
			fail := func(q string) error {
				if strings.Contains(q, duePage) {
					h.clock.add(slow)
					slow = 0
					return errors.New("disk I/O error")
				}
				if strings.Contains(q, deadlinesRead) {
					return errors.New("disk I/O error")
				}
				return nil
			}
			h.hooks.fail.Store(&fail)
			h.s.Changed(t.Context()) // an unrelated wake
			var got []time.Duration
			for {
				s := h.settle()
				if !s.armed {
					t.Fatalf("no timer: %+v", s)
				}
				got = append(got, s.wait)
				if !s.deadline.IsZero() {
					if !s.deadline.Equal(due) {
						t.Fatalf("slept until %v, want %v", s.deadline, due)
					}
					break
				}
				if len(got) > len(tc.want) {
					break
				}
				h.elapse(s)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("sleeps %v, want %v ending at the stored deadline", got, tc.want)
			}
		})
	}
}

// A permanent error parks without a deadline until an owner action: Retry
// (a successor job) runs at once.
func TestPermanentParkUntilOwnerAction(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	h.step = func(context.Context, keep.Job) Result { return Result{Err: Permanent(core.ErrNotFound)} }
	j := h.job(1, keep.Job{})
	h.start()
	h.idle()
	parked := must(h.view.Job(ctx, j.ID))
	if parked.Status != keep.JobParked || parked.Park != keep.ParkPermanent || !parked.WaitUntil.Equal(keep.Passive) || h.dueAt(j.ID).Valid {
		t.Fatal(parked)
	}
	h.mu.Lock()
	h.step = func(context.Context, keep.Job) Result { return Result{Verdict: Matched} }
	h.mu.Unlock()
	next := must(h.s.SupersedeJob(ctx, parked, keep.JobRetry))
	s := h.idle()
	if h.visited(next.ID) != 1 || must(h.view.Job(ctx, next.ID)).Status != keep.JobDone {
		t.Fatal("owner retry did not run")
	}
	h.quiet(s)
}

// A picked job waiting for evidence about its release stays parked across
// a new term; a picked job parked because its identity is unusable gets
// its new attempt.
func TestParkClassAcrossLeadership(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result Result
		visits int
	}{
		{"evidence wait", Result{Verdict: Unverified}, 1},
		{"invalid pick", Result{Err: Permanent(core.ErrSourceUnavailable)}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			j := h.job(1, keep.Job{Reason: keep.ReasonPicked, ResumeRelease: pick})
			h.step = func(context.Context, keep.Job) Result { return tc.result }
			h.start()
			h.idle()
			h.c.cycle(t)
			h.idle()
			if n := h.visited(j.ID); n != tc.visits {
				t.Fatalf("ran %d times across a new term, want %d", n, tc.visits)
			}
			if got := must(h.view.Job(t.Context(), j.ID)); got.Reason != keep.ReasonPicked || got.ResumeRelease != pick {
				t.Fatalf("pick identity lost: %+v", got)
			}
		})
	}
}

// Each change treats a parked job as the approved code treats a job in a
// timed wait. Where the change leaves the job's own intent as it was and
// nothing else replaces it (a leadership start, a settings change, a
// rekey), the park is released and runs again with the current
// revisions. Where it makes the job obsolete and its caller owns what
// follows (a binding by a match, an owner pick or a delivery, an unbind),
// the parked job is cancelled at once, never refreshed, and the binding
// the change made stays. An unkeep removes it with the keep.
func TestParkAtEachChange(t *testing.T) {
	bindTo := func(by keep.BoundBy) func(*harness, keep.Keep) {
		return func(h *harness, k keep.Keep) {
			ctx := h.t.Context()
			hold := must(h.s.PutHold(ctx, keep.Hold{Protocol: "torrent", ContentKey: "other"}))
			b := must(h.view.Bindings(ctx, k.ID))[0]
			b.HoldID, b.BoundBy = hold.ID, by
			check(h.t, h.s.Bind(ctx, b))
		}
	}
	for _, tc := range []struct {
		name    string
		before  func(*harness, keep.Keep) // before the job is created
		change  func(*harness, keep.Keep)
		release bool
	}{
		{"leadership start", nil, func(h *harness, _ keep.Keep) { h.c.cycle(h.t) }, true},
		{"settings", nil, func(h *harness, k keep.Keep) {
			must(h.s.Update(h.t.Context(), must(h.view.Get(h.t.Context(), k.ID))))
		}, true},
		{"rekey", bindUsenet("pre:1"), func(h *harness, k keep.Keep) {
			ctx := h.t.Context()
			must(h.s.RekeyUsenet(ctx, must(h.view.Bindings(ctx, k.ID))[0].HoldID, "nzb:1"))
		}, true},
		{"rekey onto a held copy", bindUsenet("pre:1"), func(h *harness, k keep.Keep) {
			ctx := h.t.Context()
			must(h.s.PutHold(ctx, keep.Hold{Protocol: "usenet", ContentKey: "nzb:1"}))
			must(h.s.RekeyUsenet(ctx, must(h.view.Bindings(ctx, k.ID))[0].HoldID, "nzb:1"))
		}, true},
		{"bound by a match", nil, bindTo(keep.BoundByMatch), false},
		{"bound by an owner pick", nil, bindTo(keep.BoundByPick), false},
		{"bound by a delivery", nil, bindTo(keep.BoundByDelivery), false},
		{"unbind", bindUsenet("pre:1"), func(h *harness, k keep.Keep) {
			check(h.t, h.s.Unbind(h.t.Context(), must(h.view.Bindings(h.t.Context(), k.ID))[0]))
		}, false},
		{"unkeep", nil, func(h *harness, k keep.Keep) { must(h.s.RemoveReason(h.t.Context(), k.ID, reason)) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			k := must(h.s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1)}, reason))
			if tc.before != nil {
				tc.before(h, k)
			}
			j := must(h.s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
			runs := 0
			h.step = func(context.Context, keep.Job) Result {
				runs++
				if runs == 1 {
					return Result{Err: Permanent(core.ErrNotFound)}
				}
				return Result{Verdict: Matched}
			}
			h.start()
			h.idle()
			tc.change(h, k)
			if tc.name == "unkeep" {
				// The job goes with the keep and its bindings.
				s := h.idle()
				if _, err := h.view.Job(ctx, j.ID); !errors.Is(err, keep.ErrNotFound) || h.visited(j.ID) != 1 {
					t.Fatalf("job after unkeep: %v, ran %d times", err, h.visited(j.ID))
				}
				h.quiet(s)
				return
			}
			bound := must(h.view.Bindings(ctx, k.ID))[0]
			s := h.idle()
			got := must(h.view.Job(ctx, j.ID))
			want, visits := keep.JobCancelled, 1
			if tc.release {
				want, visits = keep.JobDone, 2
			}
			if n := h.visited(j.ID); n != visits || got.Status != want || got.Park != "" || h.dueAt(j.ID).Valid {
				t.Fatalf("parked job ran %d times and ended %s (park %q, due %v), want %d and %s", n, got.Status, got.Park, h.dueAt(j.ID), visits, want)
			}
			if after := must(h.view.Bindings(ctx, k.ID))[0]; after.HoldID != bound.HoldID || after.Revision != bound.Revision {
				t.Fatalf("binding changed after the change: %+v, was %+v", after, bound)
			}
			h.quiet(s)
		})
	}
}

// A superseded park is finished work: no release, of any kind, makes it
// due again, and the loop stays idle.
func TestSupersededParkStaysClosed(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	k := must(h.s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1)}, reason))
	bindUsenet("pre:1")(h, k)
	h.step = func(context.Context, keep.Job) Result { return Result{Err: Permanent(core.ErrNotFound)} }
	old := must(h.s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
	h.start()
	h.idle()
	h.mu.Lock()
	h.step = func(context.Context, keep.Job) Result { return Result{Verdict: Matched} }
	h.mu.Unlock()
	next := must(h.s.SupersedeJob(ctx, must(h.view.Job(ctx, old.ID)), keep.JobRetry)) // owner Retry
	h.idle()
	for _, change := range []struct {
		name string
		do   func()
	}{
		{"settings", func() { must(h.s.Update(ctx, must(h.view.Get(ctx, k.ID)))) }},
		{"leadership start", func() { h.c.cycle(t) }},
		{"rekey", func() { must(h.s.RekeyUsenet(ctx, must(h.view.Bindings(ctx, k.ID))[0].HoldID, "nzb:1")) }},
	} {
		change.do()
		s := h.idle()
		got := must(h.view.Job(ctx, old.ID))
		if got.Status != keep.JobCancelled || got.Park != "" || h.dueAt(old.ID).Valid || h.visited(old.ID) != 1 {
			t.Fatalf("%s: superseded job %s, park %q, due %v, ran %d times", change.name, got.Status, got.Park, h.dueAt(old.ID), h.visited(old.ID))
		}
		if change.name == "rekey" {
			h.quiet(s)
		}
	}
	if h.visited(next.ID) != 1 || must(h.view.Job(ctx, next.ID)).Status != keep.JobDone {
		t.Fatal("the owner's retry did not run once")
	}
}

// A pick parked because its catalogue title is missing, then the owner
// binds another release: once the catalogue recovers, the old pick never
// runs and the owner's binding stays.
func TestOldPickDoesNotReplaceNewBinding(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	k := must(h.s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1)}, reason))
	j := must(h.s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Reason: keep.ReasonPicked, ResumeRelease: pick}))
	missing := true
	h.step = func(_ context.Context, cur keep.Job) Result {
		if missing {
			return Result{Err: Permanent(core.ErrNotFound)}
		}
		return bindAll(ctx, cur) // publishing the old pick
	}
	h.start()
	h.idle()
	hold := must(h.s.PutHold(ctx, keep.Hold{Protocol: "torrent", ContentKey: "owner-choice"}))
	b := must(h.view.Bindings(ctx, k.ID))[0]
	b.HoldID, b.BoundBy = hold.ID, keep.BoundByPick
	check(t, h.s.Bind(ctx, b))
	h.idle()
	h.mu.Lock()
	missing = false // the catalogue recovers
	h.mu.Unlock()
	must(h.s.Update(ctx, must(h.view.Get(ctx, k.ID))))
	h.idle()
	h.c.cycle(t)
	h.quiet(h.idle())
	if n := h.visited(j.ID); n != 1 {
		t.Fatalf("the old pick ran %d times", n)
	}
	if got := must(h.view.Bindings(ctx, k.ID))[0]; got.HoldID != hold.ID {
		t.Fatalf("binding %+v, want the owner's hold %d", got, hold.ID)
	}
}

// A pass that leaves a claim failed backs off, but a job whose deadline
// passed while another job's step ran is run at once, not after the backoff.
func TestBackoffKeepsPassedDeadline(t *testing.T) {
	h := newHarness(t)
	if store.DialectOf(h.db) == store.Postgres {
		t.Skip("the failing claim is a SQLite trigger")
	}
	ctx := t.Context()
	failing := h.job(1, keep.Job{})
	must(h.db.ExecContext(ctx, `CREATE TRIGGER keep_claim_fails BEFORE UPDATE ON keep_jobs WHEN old.id=`+strconv.FormatInt(failing.ID, 10)+` BEGIN SELECT RAISE(ABORT,'database is busy'); END`))
	long := h.job(2, keep.Job{})
	third := h.job(3, keep.Job{Status: keep.JobParked, WaitUntil: h.now().Add(time.Hour)})
	h.step = func(_ context.Context, j keep.Job) Result {
		if j.ID == long.ID {
			// The step outlasts the third job's deadline, which falls after
			// the pass began.
			due := h.now().Add(time.Millisecond)
			must(h.db.ExecContext(ctx, `UPDATE keep_jobs SET wait_until=?,due_at=? WHERE id=?`, due.UnixMilli(), due.UnixMilli(), third.ID))
			h.clock.add(time.Second)
		}
		return Result{Verdict: Matched}
	}
	h.start()
	s := h.settle()
	if h.visited(third.ID) != 1 {
		t.Fatalf("slept %+v before running a job already due", s)
	}
	if !s.armed || !s.deadline.IsZero() || s.wait != retryFirst {
		t.Fatalf("slept %+v, want the first backoff for the failing claim", s)
	}
}

// An expired lease that recovery cannot clear does not hide a later
// stored deadline: the retries never sleep past it, and after it they end.
func TestBackoffKeepsDueBehindSurvivingLease(t *testing.T) {
	h := newHarness(t)
	if store.DialectOf(h.db) == store.Postgres {
		t.Skip("the surviving lease is a SQLite trigger")
	}
	ctx := t.Context()
	foreign := h.job(1, keep.Job{Status: keep.JobRunning, OwnerNode: "b", LeaseUntil: h.now().Add(time.Hour)})
	must(h.db.ExecContext(ctx, `UPDATE keep_jobs SET lease_until=1 WHERE id=?`, foreign.ID))
	must(h.db.ExecContext(ctx, `CREATE TRIGGER keep_lease_survives BEFORE UPDATE ON keep_jobs WHEN old.id=`+strconv.FormatInt(foreign.ID, 10)+` BEGIN SELECT RAISE(IGNORE); END`))
	later := h.job(2, keep.Job{Status: keep.JobParked, WaitUntil: h.now().Add(3 * time.Minute)})
	laterDue := time.UnixMilli(h.dueAt(later.ID).Int64)
	h.start()
	var got []time.Duration
	for {
		s := h.settle()
		if !s.armed {
			break
		}
		got = append(got, s.wait)
		if !s.deadline.IsZero() && !s.deadline.Equal(laterDue) {
			t.Fatalf("slept until %v, want %v", s.deadline, laterDue)
		}
		if len(got) > 20 {
			t.Fatalf("no end to the retries: %v", got)
		}
		h.elapse(s)
	}
	// 30 s, 1 min, then the stored deadline 90 s on; there the job runs,
	// and a new sequence of seven ends with no timer.
	want := []time.Duration{30 * time.Second, time.Minute, 90 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute}
	if !slices.Equal(got, want) || h.visited(later.ID) != 1 {
		t.Fatalf("sleeps %v, ran %d; want %v and the job run", got, h.visited(later.ID), want)
	}
}

// A store error backs off, but never past a deadline the failing turn
// still read: here another node's lease.
func TestStoreErrorKeepsKnownDeadline(t *testing.T) {
	h := newHarness(t)
	if h.hooks == nil {
		t.Skip("the failing read is injected at the SQLite driver")
	}
	lease := time.UnixMilli(h.now().Add(3 * time.Minute).UnixMilli())
	h.job(1, keep.Job{Status: keep.JobRunning, OwnerNode: "b", LeaseUntil: lease})
	h.job(2, keep.Job{})
	h.failing(duePage)
	h.start()
	var got []time.Duration
	for range 4 {
		s := h.settle()
		got = append(got, s.wait)
		if s.deadline.Equal(lease) {
			break
		}
		if !s.armed || !s.deadline.IsZero() {
			t.Fatalf("slept %+v, want a retry or the lease deadline", s)
		}
		h.elapse(s)
	}
	if want := []time.Duration{30 * time.Second, time.Minute, 90 * time.Second}; !slices.Equal(got, want) {
		t.Fatalf("sleeps %v, want %v ending at the lease deadline", got, want)
	}
}

func bindUsenet(key string) func(*harness, keep.Keep) {
	return func(h *harness, k keep.Keep) {
		ctx := h.t.Context()
		hold := must(h.s.PutHold(ctx, keep.Hold{Protocol: "usenet", ContentKey: key}))
		b := must(h.view.Bindings(ctx, k.ID))[0]
		b.HoldID, b.BoundBy = hold.ID, keep.BoundByMatch
		check(h.t, h.s.Bind(ctx, b))
	}
}

// staleLeader is a node that believes it leads a PostgreSQL cluster at
// epoch 1. Its term ends when lead returns.
type staleLeader struct {
	*leader
	ended chan struct{}
}

func (c *staleLeader) Mode() string { return cluster.ModePostgres }
func (c *staleLeader) Epoch() int64 { return 1 }
func (c *staleLeader) RunAsLeader(ctx context.Context, _ string, fn func(context.Context)) {
	fn(ctx)
	close(c.ended)
	<-ctx.Done()
}

// A node that lost leadership before it noticed changes no job: its
// recoveries are fenced by the leadership epoch like its progress, and the
// refusal ends its term.
func TestStaleLeaderRecoveryFenced(t *testing.T) {
	for _, tc := range []struct {
		name string
		// lost hands leadership to node b at epoch 2 at a lease deadline
		// after the start, instead of before the start.
		lost bool
	}{{"at the start", false}, {"at a lease deadline", true}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			leader := func(epoch int64, node string) {
				must(h.db.ExecContext(ctx, `DELETE FROM cluster_leader`))
				must(h.db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,?,?,0)`, epoch, node))
			}
			stale := &staleLeader{leader: h.c, ended: make(chan struct{})}
			h.cl = stale
			var jobs []keep.Job
			if !tc.lost {
				leader(2, "b")
				// Its own lease and a park: both would change at an unfenced start.
				jobs = append(jobs, h.job(1, keep.Job{Status: keep.JobRunning, OwnerNode: "a", LeaseUntil: h.now().Add(time.Hour)}),
					h.job(2, keep.Job{Status: keep.JobParked, WaitUntil: keep.Passive, Park: keep.ParkPermanent}))
				h.start()
			} else {
				leader(1, "a")
				jobs = append(jobs, h.job(1, keep.Job{Status: keep.JobRunning, OwnerNode: "c", LeaseUntil: h.now().Add(time.Hour)}))
				h.start()
				if s := h.settle(); !s.armed {
					t.Fatalf("slept %+v, want the lease deadline", s)
				}
				leader(2, "b")
				must(h.db.ExecContext(ctx, `UPDATE keep_jobs SET lease_until=1 WHERE id=?`, jobs[0].ID))
				jobs[0] = must(h.view.Job(ctx, jobs[0].ID))
				h.fire()
			}
			select {
			case <-stale.ended:
			case s := <-h.slept:
				t.Fatalf("a fenced term slept %+v instead of ending", s)
			case <-time.After(hang):
				t.Fatal("the term did not end")
			}
			for _, j := range jobs {
				if got := must(h.view.Job(ctx, j.ID)); got.Status != j.Status || got.Revision != j.Revision || h.visited(j.ID) != 0 {
					t.Fatalf("stale leader changed or ran %+v", got)
				}
			}
		})
	}
}

// A due job whose stored state no claim can accept is closed, its record
// kept, and the loop goes idle instead of polling it.
func TestUnclaimableJobClosed(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	k := must(h.s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1)}, reason))
	late := must(h.s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Adds: keep.MaxAdds - 1}))
	j := late
	j.Adds = keep.MaxAdds
	must(h.s.UpdateJob(ctx, j))
	hold := keep.Hold{ReleaseID: "late", Protocol: "torrent", ContentKey: "abc"}
	route := keep.Route{ProviderID: "p", AccountFP: "a", ItemID: "1", Origin: keep.OriginAdded, Status: keep.RoutePresent}
	if err := h.s.Publish(ctx, late, hold, route, keep.Binding{BoundBy: keep.BoundByAdd}); !errors.Is(err, keep.ErrStale) {
		t.Fatal("late publication", err)
	}
	h.start()
	s := h.idle()
	got := must(h.view.Job(ctx, late.ID))
	if got.Status != keep.JobFailed || got.Reason != keep.ReasonInvalidJob || got.Outcome != keep.JobExhausted ||
		got.Adds != keep.MaxAdds+1 || len(got.Attempts) != 1 || h.dueAt(late.ID).Valid || h.visited(late.ID) != 0 {
		t.Fatalf("overspent job %+v due %v", got, h.dueAt(late.ID))
	}
	h.quiet(s)
}

// A claim that fails for a passing reason backs off, doubling, and never
// past another job's deadline.
func TestTransientClaimFailureBacksOff(t *testing.T) {
	h := newHarness(t)
	if store.DialectOf(h.db) == store.Postgres {
		t.Skip("the failing claim is a SQLite trigger")
	}
	ctx := t.Context()
	failing := h.job(1, keep.Job{})
	must(h.db.ExecContext(ctx, `CREATE TRIGGER keep_claim_fails BEFORE UPDATE ON keep_jobs WHEN old.id=`+strconv.FormatInt(failing.ID, 10)+` BEGIN SELECT RAISE(ABORT,'database is busy'); END`))
	later := h.job(2, keep.Job{Status: keep.JobParked, WaitUntil: h.now().Add(10 * time.Minute)})
	laterDue := time.UnixMilli(h.dueAt(later.ID).Int64)
	h.start()
	var got []time.Duration
	for range 8 {
		s := h.settle()
		got = append(got, s.wait)
		if s.deadline.Equal(laterDue) {
			break
		}
		if !s.armed || !s.deadline.IsZero() {
			t.Fatalf("slept %+v, want a retry or the next deadline", s)
		}
		h.elapse(s)
	}
	if want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 150 * time.Second}; !slices.Equal(got, want) {
		t.Fatalf("sleeps %v, want %v ending at the next deadline", got, want)
	}
}

// A retry deadline inside the current millisecond is stored after it.
func TestStoredDeadlineIsAfterWrite(t *testing.T) {
	db := store.OpenTest(t)
	s := testStore(db)
	ctx := t.Context()
	k := must(s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1)}, reason))
	j := must(s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
	w := worker{store: s, node: "a"}
	j = must(w.advance(ctx, j, claim, Result{}))
	var wrote time.Time
	must(s.Advance(ctx, j, "a", 0, func(_ *keep.Store, cur keep.Job, now time.Time, valid bool) (keep.Job, error) {
		wrote = now
		r := Result{Err: &core.SourceCooldownError{Until: now.Add(500 * time.Microsecond), Cause: core.ErrSourceUnavailable}}
		next, _ := transition(cur, event{action: finish, node: "a", now: now, current: valid, result: r})
		return next, nil
	}))
	var due sql.NullInt64
	check(t, db.QueryRowContext(ctx, `SELECT due_at FROM keep_jobs WHERE id=?`, j.ID).Scan(&due))
	if !due.Valid || due.Int64 <= wrote.UnixMilli() {
		t.Fatalf("stored due_at %v, written at %d", due, wrote.UnixMilli())
	}
}

// A deadline outside the stored range never makes the loop spin: the job
// is closed and the loop goes idle.
func TestExtremeDeadlineSettles(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	j := h.job(1, keep.Job{})
	must(h.db.ExecContext(ctx, `UPDATE keep_jobs SET retry_at=?,due_at=? WHERE id=?`, int64(math.MinInt64), int64(math.MinInt64), j.ID))
	spin := make(chan struct{})
	h.mu.Lock()
	h.onRead = func(n int) {
		if n == 200 {
			close(spin)
		}
	}
	h.mu.Unlock()
	h.start()
	select {
	case s := <-h.slept:
		if s.armed {
			t.Fatalf("slept %+v, want idle", s)
		}
	case <-spin:
		h.cancel()
		t.Fatal("the loop read 200 times without sleeping")
	case <-time.After(hang):
		t.Fatal("runner did not settle")
	}
	if got := must(h.view.Job(ctx, j.ID)); got.Status != keep.JobFailed || h.visited(j.ID) != 0 {
		t.Fatalf("job %+v", got)
	}
}

// A row that cannot be read is closed, its stored text kept, and the jobs
// after it still run.
func TestUnreadableRowDoesNotStarve(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	bad := h.job(1, keep.Job{})
	good := h.job(2, keep.Job{})
	must(h.db.ExecContext(ctx, `UPDATE keep_jobs SET attempts='{' WHERE id=?`, bad.ID))
	h.start()
	s := h.idle()
	if h.visited(good.ID) != 1 {
		t.Fatal("a later job starved behind an unreadable row")
	}
	var status, why, attempts string
	check(t, h.db.QueryRowContext(ctx, `SELECT status,reason,attempts FROM keep_jobs WHERE id=?`, bad.ID).Scan(&status, &why, &attempts))
	if status != "failed" || why != keep.ReasonInvalidJob || attempts != "{" || h.dueAt(bad.ID).Valid {
		t.Fatalf("unreadable row %s (%s) %q due %v", status, why, attempts, h.dueAt(bad.ID))
	}
	h.quiet(s)
}

// Under a fake clock the loop stays idle for two days: no statement
// reaches the database and it arms no timer, whether or not the timer
// would run SQL. A change wakes it, it runs the new job, and it is idle
// again. The only seams count the loop's timers, which are real timers,
// and its returns to sleep, so any wake at all fails the proof.
func TestIdleOverVirtualHours(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("the PostgreSQL driver talks over the network, outside the fake clock")
	}
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.job(1, keep.Job{Status: keep.JobDone})
		h.job(2, keep.Job{Status: keep.JobParked, WaitUntil: keep.Passive, Park: keep.ParkEvidence, Reason: keep.ReasonUnverified})
		var ran, armed, sleeps atomic.Int32
		r := Runner{Store: h.s, Cluster: h.c, NewPass: func(*keep.Store) Step {
			return stepFunc(func(context.Context, keep.Job) Result { ran.Add(1); return Result{Verdict: Matched} })
		}, seams: &seams{arm: func(_ time.Time, wait time.Duration) (<-chan time.Time, func() bool) {
			armed.Add(1)
			t := time.NewTimer(wait)
			return t.C, t.Stop
		}, asleep: func(func() bool) { sleeps.Add(1) }}}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { r.Run(ctx); close(done) }()
		defer func() { cancel(); <-done }()
		synctest.Wait()
		idle := func(when string) {
			t.Helper()
			n, a, z := h.count(), armed.Load(), sleeps.Load()
			time.Sleep(48 * time.Hour)
			synctest.Wait()
			if got, timers, wakes := h.count()-n, armed.Load()-a, sleeps.Load()-z; got != 0 || timers != 0 || wakes != 0 {
				t.Fatalf("%s: %d statements, %d timers and %d wakes over two idle days", when, got, timers, wakes)
			}
		}
		idle("started")
		n := h.count()
		h.job(3, keep.Job{})
		synctest.Wait()
		if ran.Load() != 1 || h.count() == n {
			t.Fatalf("ran %d steps and %d statements after the change, want 1 step", ran.Load(), h.count()-n)
		}
		idle("after the wake")
	})
}

// The due index holds only work the runner can act on. Rows of every status
// that all say they are due, with readable and unreadable progress: the
// loop runs what it can, closes what no write could store, takes the rest
// out of what is due, and reaches idle at the next real deadline in a
// bounded number of statements.
func TestEveryDueRowReachesIdle(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	now := h.now()
	lease := now.Add(time.Hour)
	type row struct {
		set     string // assignments after due_at=0
		args    []any
		runs    bool
		closed  bool
		due     sql.NullInt64 // after idle
		status  string
		invalid bool
	}
	retry := now.Add(2 * time.Hour).UnixMilli()
	var rows []row
	for _, invalid := range []bool{false, true} {
		attempts := "'[]'"
		if invalid {
			attempts = "'{'"
		}
		active := func(set string, args []any, status string, runs bool) row {
			return row{set: set + ",attempts=" + attempts, args: args, runs: runs && !invalid, closed: invalid, status: status, invalid: invalid}
		}
		rows = append(rows,
			active("status='queued'", nil, "queued", true),
			active("status='waiting',wait_until=1", nil, "waiting", true),
			active("status='waiting',park='evidence',wait_until=?", []any{keep.Passive.UnixMilli()}, "waiting", false),
		)
		for _, status := range []string{"done", "failed", "cancelled", "paused"} {
			rows = append(rows, row{set: "status='" + status + "',attempts=" + attempts, status: status, invalid: invalid})
		}
		rows = append(rows, row{set: "status='running',owner_node='b',lease_until=?,attempts=" + attempts, args: []any{lease.UnixMilli()}, status: "running", invalid: invalid})
	}
	rows = append(rows, row{set: "status='queued',retry_at=?", args: []any{retry}, status: "queued", due: sql.NullInt64{Int64: retry, Valid: true}})
	ids := make([]int64, len(rows))
	for i, r := range rows {
		ids[i] = h.job(int64(i+1), keep.Job{}).ID
		must(h.db.ExecContext(ctx, `UPDATE keep_jobs SET due_at=0,`+r.set+` WHERE id=?`, append(r.args, ids[i])...))
	}
	h.start()
	s := h.settle()
	if !s.armed || !s.deadline.Equal(lease) {
		t.Fatalf("slept %+v, want the lease deadline %v", s, lease)
	}
	if s.queries > 200 {
		t.Fatalf("%d statements to reach idle", s.queries)
	}
	t.Logf("%d statements, %d store calls", s.queries, s.reads)
	for i, r := range rows {
		var status, reason string
		check(t, h.db.QueryRowContext(ctx, `SELECT status,reason FROM keep_jobs WHERE id=?`, ids[i]).Scan(&status, &reason))
		want, due := r.status, r.due
		switch {
		case r.runs:
			want = "done"
		case r.closed:
			want = "failed"
		}
		if status != want || h.dueAt(ids[i]) != due || (h.visited(ids[i]) == 1) != r.runs || r.closed != (reason == keep.ReasonInvalidJob) {
			t.Errorf("row %d (%s): %s %q due %v ran %d, want %s due %v", i, r.set, status, reason, h.dueAt(ids[i]), h.visited(ids[i]), want, due)
		}
	}
	h.quiet(s)
}

// at runs fn each time the loop names the store call name, just before
// that call: the database clock moves between two of a turn's reads, as
// real time does.
func (h *harness) at(name string, fn func()) {
	h.mu.Lock()
	h.onRead = func(n int) {
		h.mu.Lock()
		last := h.reads[n-1]
		h.mu.Unlock()
		if last == name {
			fn()
		}
	}
	h.mu.Unlock()
}

// A deadline the database clock reaches between the walk and the deadline
// read is run at once: no warning, no retry, no sleep past it. Here the
// timer fires a millisecond early.
func TestDeadlineCrossedDuringATurn(t *testing.T) {
	for _, lease := range []bool{false, true} {
		name := "due job"
		if lease {
			name = "foreign lease"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			var j keep.Job
			if lease {
				j = h.job(1, keep.Job{Status: keep.JobRunning, OwnerNode: "b", LeaseUntil: h.now().Add(time.Hour)})
			} else {
				j = h.job(1, keep.Job{Status: keep.JobParked, WaitUntil: h.now().Add(time.Hour)})
			}
			h.start()
			s := h.settle()
			if !s.armed || s.wait != time.Hour {
				t.Fatalf("slept %+v, want the deadline an hour away", s)
			}
			h.clock.add(time.Hour - time.Millisecond)
			once := true
			h.at("deadlines", func() {
				if once {
					once = false
					h.clock.add(time.Millisecond)
				}
			})
			h.fire()
			s = h.settle()
			if s.armed || h.visited(j.ID) != 1 {
				t.Fatalf("slept %+v, ran the job %d times; want it run and no timer", s, h.visited(j.ID))
			}
			if got := must(h.view.Job(ctx, j.ID)); got.Status != keep.JobDone {
				t.Fatalf("job %+v, want done", got)
			}
		})
	}
}

// A job that falls due while the walk is held up by a job its claim refuses
// is run in the same turn's follow-up, at once, also on the last retry; the
// refused job keeps its own sequence.
func TestDueDuringAFailingWalkRuns(t *testing.T) {
	seven := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute}
	for _, tc := range []struct {
		name  string
		after time.Duration // when B falls due, after the start
		want  []time.Duration
	}{
		{"on the first retry", 31 * time.Second, seven},
		{"on the last retry", 61*time.Minute + 31*time.Second, seven},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if store.DialectOf(h.db) == store.Postgres {
				t.Skip("the refused claim is a SQLite trigger")
			}
			a := h.job(1, keep.Job{})
			refuse(t, h, a)
			start := h.now()
			b := h.job(2, keep.Job{Status: keep.JobParked, WaitUntil: start.Add(tc.after)})
			bDue := time.UnixMilli(h.dueAt(b.ID).Int64)
			// A's refused claim takes two seconds; B falls due meanwhile.
			h.at("unblock", func() {
				if now := h.clock.now(); now.Before(bDue) && !now.Add(2*time.Second).Before(bDue) {
					h.clock.add(2 * time.Second)
				}
			})
			h.start()
			var got []time.Duration
			for {
				s := h.settle()
				if !s.armed {
					break
				}
				got = append(got, s.wait)
				if len(got) > 10 {
					break
				}
				h.elapse(s)
			}
			if h.visited(b.ID) != 1 || !slices.Equal(got, tc.want) {
				t.Fatalf("B ran %d times; sleeps %v, want B run once and %v then none", h.visited(b.ID), got, tc.want)
			}
		})
	}
}

// refuse makes every claim of job j refused, cleanly: its update changes no
// row, so the claim finds the job stale, and the job stays due.
func refuse(t *testing.T, h *harness, j keep.Job) {
	t.Helper()
	must(h.db.ExecContext(t.Context(), `CREATE TRIGGER keep_claim_refused BEFORE UPDATE ON keep_jobs WHEN old.id=`+strconv.FormatInt(j.ID, 10)+` BEGIN SELECT RAISE(IGNORE); END`))
}

// claimSQL is the first statement of every claim.
const claimSQL = "SELECT revision FROM keep_titles WHERE id=?"

// deadlineRow is one case of the deadline and retry tables.
type deadlineRow struct {
	// walk is how the walk goes: ok; refused (A's claim is refused and A
	// stays due); busy (every claim fails in the store); error (the due
	// page fails, after the walk read its clock); error without clock (the
	// walk cannot read its clock). An error walk fails on every turn, or
	// until the turn under test, or through it, or through the turn after
	// the one C commits in (or after, for a wake between turns).
	walk    string
	readErr bool   // the deadline read of the turn under test fails
	at      string // job B's deadline: before the walk's clock, during the turn (before the read), ten minutes after the turn, or none (no job B)
	seventh bool   // the turn under test is the seventh retry, not the first
	// clock is which clock crosses B's deadline before or during the turn:
	// even (both), database ahead (the database clock alone) or database
	// behind (the local clock alone).
	clock string
	// wake is when job C commits, due at once, with its wake: none; walk
	// (during the turn's walk, after it read the highest id, or as its clock
	// fails); read (just before the turn's deadline read); again (just
	// before the deadline read of a turn entered at once after the turn
	// under test, if there is one); timer (as the loop leaves the armed
	// sleep after the turn under test through its timer, before the next
	// turn starts); both (the timer of that sleep fires and C commits before
	// the loop chooses, so both are ready).
	wake string
	blip bool            // the walk of the turn after C's commit fails once in the store
	want []time.Duration // every sleep until idle; nil: not checked
}

func (r deadlineRow) String() string {
	s := fmt.Sprintf("walk %s, read error %v, deadline %s, seventh retry %v, clock %s, wake %s", r.walk, r.readErr, r.at, r.seventh, r.clock, r.wake)
	if r.blip {
		s += ", then a store failure"
	}
	return s
}

// turnRecord is one turn as the test saw it.
type turnRecord struct {
	store bool // a failure the test injected hit it
	woken bool // C committed, with its wake, during it or in the sleep after it
	slept bool // the loop slept after it
	due   bool // work was due as it slept
}

// lastRetry reports whether the loop may sleep with no timer while work is
// due after these turns, from the test's own record: which turns a failure
// it injected hit, and, for a walk whose claim of A is always refused, that
// every other turn left A behind. Counting from the last wake, either the
// store failed in the last turn and in every turn back to the eighth that
// slept (the first failure and its seven retries), with no completed turn
// between; or A was refused in the last turn and in the turns before it
// back to the eighth that slept, the turns the store failed in aside. A
// completed turn that refuses nothing ends the second count, and a turn
// that runs again at once adds to neither.
func lastRetry(hist []turnRecord, refused bool) (bool, int) {
	last, n := len(hist)-1, 0
	for k := last; k >= 0 && !hist[k].woken; k-- {
		switch {
		case hist[last].store && !hist[k].store, !hist[last].store && !refused:
			return n > retryTries, n
		case hist[last].store == hist[k].store && hist[k].slept:
			n++
		}
	}
	return n > retryTries, n
}

// runDeadlineRow drives one row: job A is the one a refused or busy walk
// cannot run, and job B's stored deadline is remembered from the first
// read. The turn under test is the first or the seventh retry (for a walk
// that works, the deadline timer firing one second early). B's deadline is
// crossed by two seconds just before the walk, or just before the deadline
// read, or falls ten minutes after the turn. It returns every sleep the
// loop takes until it is idle, and checks at every sleep with no timer that
// work is due only after a last retry (lastRetry).
func runDeadlineRow(t *testing.T, r deadlineRow) []time.Duration {
	h := newHarness(t)
	ctx := t.Context()
	var mu sync.Mutex
	var hist []turnRecord
	var sleptAt []int // sleeps before each turn
	sleeps, turnN, cTurn := 0, 0, 0
	var walking, readFailed, afterUnder, firedEarly bool
	var c keep.Job
	hit := func() { // the store failed in this turn
		hist[len(hist)-1].store = true
	}
	commitC := func() { // under mu
		if c.ID == 0 {
			mu.Unlock()
			c = h.job(3, keep.Job{})
			mu.Lock()
			hist[len(hist)-1].woken, cTurn = true, turnN
		}
	}
	under := map[bool]int{false: 2, true: 8}[r.seventh]
	noClock := strings.HasPrefix(r.walk, "error without clock")
	fails := func() bool { // whether this turn's walk fails, under mu
		switch {
		case strings.HasSuffix(r.walk, "through the wake"):
			return cTurn == 0 || turnN <= cTurn+1
		case strings.HasSuffix(r.walk, "until the turn"):
			return turnN < under
		case strings.HasSuffix(r.walk, "through the turn"):
			return turnN <= under
		}
		return strings.HasPrefix(r.walk, "error")
	}
	h.s.SetDatabaseClock(func(ctx context.Context) (time.Time, error) {
		mu.Lock()
		defer mu.Unlock()
		if noClock && walking && fails() {
			walking = false
			hit()
			if r.wake == "walk" && turnN == under {
				commitC()
			}
			return time.Time{}, errors.New("database is unreachable")
		}
		return h.clock.database(ctx)
	})
	fail := func(q string) error {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(q, duePage) && walking:
			walking = false
			if r.wake == "walk" && turnN == under {
				commitC()
			}
			if r.blip && cTurn > 0 && turnN == cTurn+1 && !hist[len(hist)-1].store {
				hit()
				return errors.New("disk I/O error")
			}
			if !noClock && fails() {
				hit()
				return errors.New("disk I/O error")
			}
		case strings.Contains(q, claimSQL) && r.walk == "busy":
			hit()
			return errors.New("database is busy")
		case strings.Contains(q, deadlinesRead) && r.readErr && turnN == under && !readFailed:
			readFailed = true
			hit()
			return errors.New("disk I/O error")
		}
		return nil
	}
	h.hooks.fail.Store(&fail)
	if r.walk == "refused" || r.walk == "busy" {
		a := h.job(1, keep.Job{})
		if r.walk == "refused" {
			refuse(t, h, a)
		}
	}
	T := 30 * time.Second
	if r.seventh {
		T = 61*time.Minute + 30*time.Second
	}
	if r.walk == "ok" {
		T = time.Minute
	}
	D := T + time.Second
	if r.at == "after" {
		D = T + 10*time.Minute
	}
	early := time.Duration(0)
	if r.walk == "ok" && r.at != "none" {
		early = D - T
	}
	cross := func() {
		switch r.clock {
		case "database ahead":
			h.clock.ahead(2 * time.Second)
		case "database behind":
			h.clock.ahead(-2 * time.Second)
		default:
			h.clock.add(2 * time.Second)
		}
	}
	var b keep.Job
	if r.at != "none" {
		b = h.job(2, keep.Job{Status: keep.JobParked, WaitUntil: epoch.Add(D)})
	}
	h.mu.Lock()
	h.onRead = func(n int) {
		h.mu.Lock()
		name := h.reads[n-1]
		h.mu.Unlock()
		mu.Lock()
		defer mu.Unlock()
		switch name {
		case "requeue", "requeue-expired":
			turnN++
			hist = append(hist, turnRecord{})
			sleptAt = append(sleptAt, sleeps)
		case "walk":
			walking = true
			if turnN == under && r.at == "before" {
				cross()
			}
		case "deadlines":
			walking = false
			if turnN == under && r.at == "during" {
				cross()
			}
			again := turnN > under && cTurn == 0 && sleptAt[turnN-1] == sleptAt[turnN-2]
			if r.wake == "read" && turnN == under || r.wake == "again" && again {
				commitC()
			}
		}
	}
	h.onSleep = func(s sleep) {
		mu.Lock()
		defer mu.Unlock()
		sleeps++
		if len(hist) == 0 {
			return
		}
		at := must(h.clock.database(ctx))
		var due int
		check(t, h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_jobs WHERE (due_at IS NOT NULL AND due_at<=?) OR (status='running' AND lease_until<=?)`, at.UnixMilli(), at.UnixMilli()).Scan(&due))
		last := &hist[len(hist)-1]
		last.slept, last.due = true, due > 0
		if turnN == under && s.armed {
			afterUnder = true
			if r.wake == "both" && c.ID == 0 {
				// The timer fires and C commits before the loop chooses.
				h.clock.add(s.wait)
				h.mu.Lock()
				h.timer <- time.Time{}
				h.mu.Unlock()
				firedEarly = true
				commitC()
			}
		}
		if !s.armed && !s.pending && due > 0 {
			if ok, n := lastRetry(hist, r.walk == "refused"); !ok {
				t.Errorf("no timer with %d jobs due after turn %d (%+v), %d retries of its kind; turns %+v", due, len(hist), *last, n, hist)
			}
		}
	}
	h.onStop = func() {
		mu.Lock()
		defer mu.Unlock()
		if r.wake == "timer" && afterUnder {
			commitC()
		}
	}
	h.mu.Unlock()
	h.start()
	var got []time.Duration
	for {
		s := h.settle()
		if !s.armed {
			break
		}
		got = append(got, s.wait)
		if len(got) == 40 {
			t.Errorf("no end after %v", got)
			break
		}
		mu.Lock()
		skip := firedEarly
		firedEarly = false
		mu.Unlock()
		if skip {
			continue // its timer has fired already
		}
		if early > 0 {
			// A working walk: the deadline timer fires early, at T.
			h.clock.add(s.wait - early)
			early = 0
			h.fire()
			continue
		}
		h.elapse(s)
	}
	// Every walk that works after the jobs fall due runs them.
	runs := !strings.HasPrefix(r.walk, "error") && r.walk != "busy" || strings.HasSuffix(r.walk, "the turn") || strings.HasSuffix(r.walk, "the wake")
	if ran := h.visited(b.ID) > 0; b.ID != 0 && ran != runs {
		t.Errorf("job with the deadline ran %v, want %v", ran, runs)
	}
	mu.Lock()
	defer mu.Unlock()
	if c.ID != 0 && runs && h.visited(c.ID) == 0 {
		t.Errorf("job C, committed with its wake in turn %d, never ran", cTurn)
	}
	return got
}

// skipRow leaves out the rows whose outcome another row of the table
// already has, for the same reason: a wake during the walk (after it read
// the highest id) is the state of a wake just before the deadline read; a
// local clock crossing alone is not seen by the walk or the read, so before
// and during are one; a claim failing in the store and a due page failing
// are the same failed turn once the walk ends; and the walk failing as it
// reads its clock differs from failing after it only with the database
// clock ahead, where the turn runs again on the database's reading rather
// than as a deadline the walk could not see. A wake as the timer fires has
// the outcome of one with both ready (a named row), and adds outcomes only
// with B's deadline during or after the turn, on even clocks or with the
// database clock ahead, for walks that do not heal just after the turn.
func skipRow(walk, at, clock, wake string, seventh bool) bool {
	switch {
	case walk == "ok" && seventh, at == "after" && clock != "even":
		return true // a working walk does not retry; nothing crosses a later deadline
	case clock == "database behind" && at == "during":
		return true
	case walk == "busy" && (clock != "even" || wake != "none"):
		return true
	case walk == "error without clock" && wake != "none":
		return true
	case walk == "error without clock through the turn" && clock != "database ahead":
		return true
	case wake == "both":
		return true
	case wake == "timer" && (strings.HasSuffix(walk, "through the turn") || at == "before" || clock == "database behind"):
		return true
	}
	return false
}

// The deadline and retry table: every combination of how the walk goes,
// the deadline read, where B's deadline falls and which clock crosses it,
// how far the retries have gone, and when a new job commits with its wake.
// In every row the loop ends, sleeps with no timer while work is due only
// after a last retry, and runs every job a working walk can run. Rows on
// even clocks with no new job also have their exact sleeps.
func TestDeadlineAndRetryTable(t *testing.T) {
	if store.DialectOf(store.OpenTest(t)) == store.Postgres {
		t.Skip("the failures are injected at the SQLite driver")
	}
	s, m := time.Second, time.Minute
	seven := []time.Duration{30 * s, m, 2 * m, 4 * m, 8 * m, 16 * m, 30 * m}
	cat := func(parts ...[]time.Duration) []time.Duration {
		var out []time.Duration
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	// want is the exact sequence for a row on even clocks with no new job.
	want := func(r deadlineRow) []time.Duration {
		switch {
		case r.walk == "ok" && r.at != "after" && !r.readErr:
			return []time.Duration{m + s} // the deadline's own sleep; the early turn runs B
		case r.walk == "ok" && r.at != "after":
			return []time.Duration{m + s, 30 * s} // the failed read is retried once
		case r.walk == "ok" && !r.readErr:
			return []time.Duration{11 * m, 10 * m}
		case r.walk == "ok":
			return []time.Duration{11 * m, 30 * s, 9*m + 30*s}
		case strings.HasSuffix(r.walk, "the turn"):
			// The store heals at or just after the turn under test.
			until := strings.HasSuffix(r.walk, "until the turn")
			switch {
			case r.seventh && r.at != "after":
				return seven
			case r.seventh:
				return cat(seven, []time.Duration{10 * m})
			case r.at != "after":
				return []time.Duration{30 * s}
			case until && !r.readErr:
				return []time.Duration{30 * s, 10 * m}
			}
			return []time.Duration{30 * s, m, 9 * m}
		case r.at != "after":
			// B's deadline passed in the turn: it runs at once, and the
			// retries go on where they were.
			return seven
		case r.walk == "refused" && r.readErr && !r.seventh:
			// The failed read is a store retry; the row retries go on
			// after it, and stop once at B's deadline.
			return []time.Duration{30 * s, 30 * s, m, 2 * m, 4 * m, 2*m + 30*s, 16 * m, 30 * m}
		case r.walk == "refused" && r.readErr:
			return cat(seven, []time.Duration{30 * s, 9*m + 30*s})
		case !r.seventh:
			// The retries stop once at B's deadline and go on where they were.
			return []time.Duration{30 * s, m, 2 * m, 4 * m, 3 * m, 16 * m, 30 * m}
		}
		return cat(seven, []time.Duration{10 * m})
	}
	var rows []deadlineRow
	for _, walk := range []string{"ok", "refused", "busy", "error", "error without clock", "error until the turn", "error through the turn", "error without clock through the turn"} {
		for _, readErr := range []bool{false, true} {
			for _, at := range []string{"before", "during", "after"} {
				for _, seventh := range []bool{false, true} {
					for _, clock := range []string{"even", "database ahead", "database behind"} {
						for _, wake := range []string{"none", "read", "again", "timer", "both"} {
							if skipRow(walk, at, clock, wake, seventh) {
								continue
							}
							r := deadlineRow{walk: walk, readErr: readErr, at: at, seventh: seventh, clock: clock, wake: wake}
							if clock == "even" && wake == "none" {
								r.want = want(r)
							}
							rows = append(rows, r)
						}
					}
				}
			}
		}
	}
	for _, r := range rows {
		t.Run(r.String(), func(t *testing.T) {
			t.Parallel()
			if got := runDeadlineRow(t, r); r.want != nil && !slices.Equal(got, r.want) {
				t.Errorf("sleeps %v, want %v", got, r.want)
			}
		})
	}
}

// Interleavings that once left due work with no timer before the last
// retry, or lost a wake, with their exact sleeps. In the wake rows the
// store fails on every turn through the seventh retry and the turn after
// C's wake, and works after that: the wake starts the store retries afresh,
// so C runs one retry later.
func TestTimerlessOnlyAfterTheLastRetry(t *testing.T) {
	if store.DialectOf(store.OpenTest(t)) == store.Postgres {
		t.Skip("the failures are injected at the SQLite driver")
	}
	s, m := time.Second, time.Minute
	seven := []time.Duration{30 * s, m, 2 * m, 4 * m, 8 * m, 16 * m, 30 * m}
	for name, r := range map[string]deadlineRow{
		// The database clock reaches B's deadline a round trip before the
		// local clock does; the seventh store retry fails and reads the
		// deadlines; the store then works. B's deadline passed, by the
		// database's reading: the loop runs again at once and runs B.
		"database clock ahead on the seventh store retry": {walk: "error through the turn", at: "before", seventh: true, clock: "database ahead", wake: "none", want: seven},
		// The store works again on the seventh store retry; C commits with
		// its wake before the deadline read, so the turn runs again at
		// once, and that walk fails once in the store. The completed turn
		// and the wake started both counts afresh: C runs after one retry.
		"wake during a turn that runs again, then a store failure": {walk: "error until the turn", at: "none", seventh: true, clock: "even", wake: "read", blip: true, want: append(slices.Clone(seven), 30*s)},
		// C commits as the loop leaves its sleep through the timer (B's
		// deadline, after the last retry), before the next turn starts.
		"wake as the timer fires": {walk: "error through the wake", at: "after", seventh: true, clock: "even", wake: "timer", want: append(slices.Clone(seven), 10*m, 30*s)},
		// The timer has fired and C's wake has come when the loop chooses;
		// whichever it takes, the wake is seen. Run several times, as the
		// choice is the runtime's. Taking the wake leaves B's deadline
		// remembered, and it has passed when the next turn fails, so that
		// turn runs again at once instead of after 30 seconds.
		"wake and timer both ready": {walk: "error through the wake", at: "after", seventh: true, clock: "even", wake: "both", want: append(slices.Clone(seven), 10*m, 30*s)},
		// C commits during a turn that runs again at once: B's deadline
		// passed during it, seen as a deadline the walk could not see.
		"wake during a turn that runs again at once": {walk: "error through the wake", at: "during", seventh: true, clock: "even", wake: "read", want: append(slices.Clone(seven), 30*s)},
		// C commits during a turn the store failed whose remembered
		// deadline passed, so it runs again at once.
		"wake during a turn run again for a passed deadline": {walk: "error without clock through the wake", at: "before", seventh: true, clock: "even", wake: "read", want: append(slices.Clone(seven), 30*s)},
	} {
		t.Run(name, func(t *testing.T) {
			n := 1
			if r.wake == "both" {
				n = 8
			}
			for range n {
				got := runDeadlineRow(t, r)
				if r.wake == "both" && slices.Equal(got, r.want[:len(r.want)-1]) {
					continue // the wake was taken
				}
				if !slices.Equal(got, r.want) {
					t.Errorf("sleeps %v, want %v", got, r.want)
				}
			}
		})
	}
}
