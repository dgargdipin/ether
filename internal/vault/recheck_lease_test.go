package vault

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// node is another rechecker on the same vault and clock as run.r.
func (run *recheckRun) node() *Rechecker {
	r := NewRechecker(run.lib, run.v, func() (string, bool) { return run.scope, run.locked }, nil)
	r.now = func() time.Time { return run.now }
	run.t.Cleanup(r.Close)
	return r
}

func (run *recheckRun) holder() (string, time.Time) {
	run.t.Helper()
	var node string
	var expires int64
	if err := run.db.QueryRowContext(run.t.Context(), `SELECT node_id, expires_at FROM vault_recheck_lease WHERE id=1`).Scan(&node, &expires); err != nil {
		run.t.Fatal(err)
	}
	return node, time.UnixMilli(expires)
}

// A node that stops answering holds the walk no longer than the pause it
// announced plus recheckLeaseGrace: another node checks nothing before
// then and takes the walk over after, whatever the pause was. (A node
// locked out gives the walk back at once: see the test after this one.)
func TestRecheckTakeoverAfterTheOwnerStops(t *testing.T) {
	gap := time.Hour / recheckPerHour
	for _, tc := range []struct {
		name  string
		prep  func(run *recheckRun, second string) time.Duration // the owner's last pause
		after int                                                // the record (in walk order) the successor checks first
	}{
		{name: "during the pace after a check", prep: func(run *recheckRun, _ string) time.Duration {
			wait, _ := run.r.step(run.t.Context())
			return wait
		}, after: 1},
		{name: "during the hour between retries", prep: func(run *recheckRun, second string) time.Duration {
			run.v.answers[second] = errors.New("connection reset")
			run.r.step(run.t.Context())
			run.now = run.now.Add(gap)
			run.r.step(run.t.Context())
			run.now = run.now.Add(gap)
			wait, _ := run.r.step(run.t.Context())
			if wait != time.Hour-2*gap {
				run.t.Fatalf("owner's pause %v, want the rest of the hour", wait)
			}
			return wait
		}, after: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newRecheckRun(t)
			run.add("a", "S1", 10)
			run.add("b", "S1", 11)
			run.v.answers["a@x"], run.v.answers["b@x"] = errMissing, errMissing
			order := strings.Fields(run.inKeyOrder("a", "b"))
			pause := tc.prep(run, order[1])
			before := run.v.seen()
			owner, _ := run.holder()
			if owner != run.r.node {
				t.Fatalf("the walk is held by %q, not the owner", owner)
			}
			successor := run.node()
			run.now = run.now.Add(pause + recheckLeaseGrace - time.Second)
			if wait, _ := successor.step(t.Context()); wait != recheckOwnerRetry {
				t.Fatalf("successor before the hold ends: wait %v", wait)
			}
			run.expect("checks before the hold ends", run.v.seen(), before)
			run.now = run.now.Add(2 * time.Second)
			successor.step(t.Context())
			if got, _ := run.holder(); got != successor.node {
				t.Fatalf("after the hold the walk is %q's", got)
			}
			run.expect("checks after the takeover", run.v.seen(), strings.TrimSpace(before+" "+order[tc.after]))
		})
	}
}

// A node locked out gives the walk back, keeping the time of its last
// check, and parks; a node whose providers answer carries on at the
// deployment's pace. When every node is locked out nobody holds the walk,
// nothing is checked and every node parks with no timer.
func TestRecheckLockedOutNodeGivesTheWalkBack(t *testing.T) {
	gap := time.Hour / recheckPerHour
	for _, tc := range []struct {
		name       string
		peerLocked bool
		at         time.Duration // when the peer steps, after the owner's check began
		wait       time.Duration // the peer's pause (0: it parks)
		checks     int           // checks in all
	}{
		{name: "the peer can check, after the pace", at: gap, wait: gap, checks: 2},
		{name: "the peer can check, within the pace", at: time.Minute, wait: gap - time.Minute, checks: 1},
		{name: "every node locked out", peerLocked: true, at: gap, checks: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newRecheckRun(t)
			run.add("a", "S1", 10)
			run.add("b", "S1", 11)
			run.v.answers["a@x"], run.v.answers["b@x"] = errMissing, errMissing
			began := run.now
			run.r.step(t.Context())
			run.locked = true // the owner's providers lock it out
			if wait, idle := run.r.step(t.Context()); !idle || !run.r.parked.Load() {
				t.Fatalf("locked-out owner: wait %v idle %v", wait, idle)
			}
			if got, _ := run.holder(); got != "" {
				t.Fatalf("a locked-out owner still holds the walk (%q)", got)
			}
			peer := NewRechecker(run.lib, run.v, func() (string, bool) { return run.scope, tc.peerLocked }, nil)
			peer.now = func() time.Time { return run.now }
			defer peer.Close()
			run.now = began.Add(tc.at)
			if wait, idle := peer.step(t.Context()); wait != tc.wait || idle != tc.peerLocked {
				t.Fatalf("peer waits %v (idle %v), want %v", wait, idle, tc.wait)
			}
			if got := len(strings.Fields(run.v.seen())); got != tc.checks {
				t.Fatalf("%d checks (%q), want %d", got, run.v.seen(), tc.checks)
			}
			holder, _ := run.holder()
			if tc.peerLocked && holder != "" || !tc.peerLocked && holder != peer.node {
				t.Fatalf("walk held by %q", holder)
			}
			if wait, idle := run.r.step(t.Context()); !idle {
				t.Fatalf("locked-out owner again: wait %v", wait)
			}
			if again, _ := run.holder(); again != holder {
				t.Fatalf("the locked-out owner's step moved the walk from %q to %q", holder, again)
			}
			if got := len(strings.Fields(run.v.seen())); got != tc.checks {
				t.Fatalf("the locked-out owner checked: %q", run.v.seen())
			}
		})
	}
}

// Nodes claiming a free walk at once: exactly one holds it, on the
// database's own clock.
func TestRecheckOneClaimWins(t *testing.T) {
	run := newRecheckRun(t)
	run.lib.leaseNow = nil
	for round := range 10 {
		var wg sync.WaitGroup
		owned := make([]bool, 8)
		errs := make([]error, 8)
		start := make(chan struct{})
		for i := range owned {
			wg.Go(func() {
				<-start
				owned[i], _, errs[i] = run.lib.ClaimRecheck(t.Context(), fmt.Sprint("n", round, "-", i), time.Minute, 0)
			})
		}
		close(start)
		wg.Wait()
		n := 0
		for i, ok := range owned {
			if errs[i] != nil {
				t.Fatalf("claim %d: %v", i, errs[i])
			}
			if ok {
				n++
				if err := run.lib.ReleaseRecheck(t.Context(), fmt.Sprint("n", round, "-", i)); err != nil {
					t.Fatal(err)
				}
			}
		}
		if n != 1 {
			t.Fatalf("round %d: %d nodes hold the walk", round, n)
		}
	}
}

// leaseHookStore runs hook before each listing and onGet before each read
// of a record, and can fail renewals.
type leaseHookStore struct {
	*library
	hook     func(n int)
	onGet    func()
	lists    int
	stampErr error
}

func (s *leaseHookStore) Get(ctx context.Context, k Key) (*Record, error) {
	if s.onGet != nil {
		s.onGet()
	}
	return s.library.Get(ctx, k)
}

func (s *leaseHookStore) StaleDead(ctx context.Context, after Key, limit int) ([]Entry, error) {
	s.lists++
	if s.hook != nil {
		s.hook(s.lists)
	}
	return s.library.StaleDead(ctx, after, limit)
}

func (s *leaseHookStore) StampRecheck(ctx context.Context, node string, hold time.Duration) (bool, error) {
	if s.stampErr != nil {
		return false, s.stampErr
	}
	return s.library.StampRecheck(ctx, node, hold)
}

// A node whose hold is gone when its next check would begin checks nothing
// more: it stops at once, leaves the walk to its holder and starts afresh
// if it holds the walk again. A renewal that fails ends the walk: the node
// gives it back and idles.
func TestRecheckStopsWhenItsHoldIsGone(t *testing.T) {
	gap := time.Hour / recheckPerHour
	for _, tc := range []struct {
		name string
		hook func(run *recheckRun, s *leaseHookStore) func(n int)
		held string // who holds the walk afterwards ("" free)
		idle bool   // the walk ended (else the node waits to take it over)
	}{
		{name: "another node took it", hook: func(run *recheckRun, _ *leaseHookStore) func(int) {
			return func(n int) {
				if n == 2 {
					run.db.ExecContext(run.t.Context(), `UPDATE vault_recheck_lease SET node_id='other', expires_at=? WHERE id=1`, run.now.Add(time.Hour).UnixMilli())
				}
			}
		}, held: "other"},
		{name: "the hold lapsed and another node claimed it", hook: func(run *recheckRun, _ *leaseHookStore) func(int) {
			return func(n int) {
				if n == 2 {
					run.now = run.now.Add(time.Hour)
					if ok, _, _ := run.lib.ClaimRecheck(run.t.Context(), "other", time.Hour, 0); !ok {
						run.t.Error("the lapsed hold was not free")
					}
				}
			}
		}, held: "other"},
		{name: "the renewal fails", hook: func(_ *recheckRun, s *leaseHookStore) func(int) {
			return func(n int) {
				if n == 2 {
					s.stampErr = errors.New("connection lost")
				}
			}
		}, idle: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newRecheckRun(t)
			run.add("a", "S1", 10)
			run.add("b", "S1", 11)
			run.v.answers["a@x"], run.v.answers["b@x"] = errMissing, errMissing
			s := &leaseHookStore{library: run.lib}
			s.hook = tc.hook(run, s)
			r := NewRechecker(s, run.v, func() (string, bool) { return run.scope, run.locked }, nil)
			r.now = func() time.Time { return run.now }
			defer r.Close()
			if wait, _ := r.step(t.Context()); wait != gap {
				t.Fatalf("first step: wait %v", wait)
			}
			first := run.v.seen()
			run.now = run.now.Add(gap)
			if wait, idle := r.step(t.Context()); idle != tc.idle || !idle && wait != recheckOwnerRetry {
				t.Fatalf("step without the hold: wait %v idle %v", wait, idle)
			}
			run.expect("checks", run.v.seen(), first)
			if r.pass != "" || r.cursor != "" {
				t.Fatalf("the walk kept its place: pass %q cursor %q", r.pass, r.cursor)
			}
			if got, _ := run.holder(); got != tc.held {
				t.Fatalf("walk held by %q, want %q", got, tc.held)
			}
		})
	}
}

// The pace is the deployment's: a node that takes the walk over, by a
// handover or after a hold lapsed, begins no check sooner than the pace
// after the last check anywhere, measured from when that check began.
func TestRecheckPaceHoldsAcrossATakeover(t *testing.T) {
	gap := time.Hour / recheckPerHour
	for _, tc := range []struct {
		name     string
		takeover func(run *recheckRun)
		at       time.Duration // when the successor first steps, after the owner's check began
		wait     time.Duration // its pause before checking
	}{
		{name: "handed back", takeover: func(run *recheckRun) { run.r.giveBack() }, at: time.Minute, wait: gap - time.Minute},
		{name: "handed back at once", takeover: func(run *recheckRun) { run.r.giveBack() }, wait: gap},
		{name: "a slow check, handed back", takeover: func(run *recheckRun) { run.r.giveBack() }, at: gap - time.Second, wait: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newRecheckRun(t)
			run.add("a", "S1", 10)
			run.add("b", "S1", 11)
			run.v.answers["a@x"], run.v.answers["b@x"] = errMissing, errMissing
			began := run.now
			run.r.step(t.Context())
			first := run.v.seen()
			tc.takeover(run)
			successor := run.node()
			run.now = began.Add(tc.at)
			if wait, _ := successor.step(t.Context()); wait != tc.wait {
				t.Fatalf("successor waits %v, want %v", wait, tc.wait)
			}
			run.expect("checks within the pace", run.v.seen(), first)
			run.now = run.now.Add(tc.wait)
			successor.step(t.Context())
			if got := strings.Fields(run.v.seen()); len(got) != 2 {
				t.Fatalf("checks after the pace: %q", run.v.seen())
			}
		})
	}
}

// The pace counts from a stamp taken just before the verification, not
// from the step that led to it: a slow read of the stored copy before the
// verification does not shorten the next pause.
func TestRecheckPaceCountsFromTheCheck(t *testing.T) {
	gap := time.Hour / recheckPerHour
	run := newRecheckRun(t)
	run.add("a", "S1", 10)
	run.add("b", "S1", 11)
	run.v.answers["a@x"], run.v.answers["b@x"] = errMissing, errMissing
	s := &leaseHookStore{library: run.lib, onGet: func() { run.now = run.now.Add(40 * time.Second) }}
	r := NewRechecker(s, run.v, func() (string, bool) { return run.scope, run.locked }, nil)
	r.now = func() time.Time { return run.now }
	defer r.Close()
	r.step(t.Context())
	began := run.now // the read took 40 s; the verification began after it
	// 20 s short of the pace after the stamp; a stamp taken before the
	// read would put this 20 s past it.
	run.now = began.Add(gap - 20*time.Second)
	if wait, _ := r.step(t.Context()); wait <= 0 {
		t.Fatal("checked within the pace")
	}
	run.expect("checks", fmt.Sprint(len(strings.Fields(run.v.seen()))), "1")
}

// A walk parked by a lockout or sleeping between steps holds no database
// connection and no lock, and a kick wakes the production wait at once.
func TestRecheckSleepsHoldingNothing(t *testing.T) {
	run := newRecheckRun(t)
	run.lib.leaseNow = nil
	run.add("a", "S1", 10)
	run.v.answers["a@x"] = errMissing
	r := NewRechecker(run.lib, run.v, func() (string, bool) { return run.scope, run.locked }, nil)
	defer r.Close()
	held := func() string {
		st := run.db.Stats()
		var advisory int
		if store.DialectOf(run.db) == store.Postgres {
			// Advisory locks held by any session on this test's database.
			if err := run.db.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid
				WHERE l.locktype='advisory' AND a.datname=current_database() AND l.pid<>pg_backend_pid()`).Scan(&advisory); err != nil {
				t.Errorf("reading the locks: %v", err)
			}
		}
		return fmt.Sprintf("%d connections in use, %d advisory locks", st.InUse, advisory)
	}
	sleeping := make(chan string, 4)
	paces := make(chan time.Duration, 4)
	woke := make(chan bool, 4)
	r.wait = func(ctx context.Context, d time.Duration, wake <-chan struct{}) (bool, bool) {
		sleeping <- held()
		paces <- d
		// The production wait, with a timer that never fires first: only
		// the kick (or the end of the test) can end it.
		woken, alive := sleepCtx(ctx, math.MaxInt64, wake)
		woke <- woken
		return woken, alive
	}
	parked := make(chan string, 4)
	r.onIdle = func() { parked <- held() }
	run.locked = true
	r.Kick()
	got := <-parked
	run.expect("while parked by a lockout", got, "0 connections in use, 0 advisory locks")
	run.locked = false
	r.WakeAfterLockout()
	got = <-sleeping
	run.expect("after the check", got, "0 connections in use, 0 advisory locks")
	if d := <-paces; d <= 0 || d > time.Hour/recheckPerHour {
		t.Fatalf("after the check: a pause of %v, want the pace", d)
	}
	run.expect("checks", run.v.seen(), "a@x")
	r.Kick()
	if !<-woke {
		t.Fatal("the kick did not wake the pause after the check")
	}
}

// sleepCtx ends on its timer, a wake or the end of its context, and says
// which.
func TestSleepCtx(t *testing.T) {
	for _, tc := range []struct {
		name         string
		d            time.Duration
		wake, cancel bool
		woken, alive bool
	}{
		{name: "timer", d: time.Millisecond, alive: true},
		{name: "woken", d: time.Hour, wake: true, woken: true, alive: true},
		{name: "ended", d: time.Hour, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wake := make(chan struct{}, 1)
			if tc.wake {
				wake <- struct{}{}
			}
			if tc.cancel {
				cancel()
			}
			woken, alive := sleepCtx(ctx, tc.d, wake)
			if woken != tc.woken || alive != tc.alive {
				t.Fatalf("woken %v alive %v", woken, alive)
			}
		})
	}
}

// The lease's table comes with a fresh database and with an upgrade from
// the version before it, which keeps every record.
func TestRecheckLeaseMigration(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		t.Run(map[bool]string{false: "fresh", true: "upgrade"}[upgrade], func(t *testing.T) {
			run := newRecheckRun(t)
			run.add("a", "S1", 10)
			if upgrade {
				for _, stmt := range []string{
					`DROP TABLE vault_recheck_lease`,
					`DELETE FROM schema_migrations WHERE component='vault' AND version>=24`,
				} {
					if _, err := run.db.ExecContext(t.Context(), stmt); err != nil {
						t.Fatal(err)
					}
				}
				if err := store.Migrate(t.Context(), run.db); err != nil {
					t.Fatal(err)
				}
			}
			var rows, version int
			if err := run.db.QueryRowContext(t.Context(), `SELECT count(*) FROM vault_recheck_lease`).Scan(&rows); err != nil || rows != 1 {
				t.Fatalf("lease rows %d (%v), want 1", rows, err)
			}
			if err := run.db.QueryRowContext(t.Context(), `SELECT max(version) FROM schema_migrations WHERE component='vault'`).Scan(&version); err != nil || version != 25 {
				t.Fatalf("vault version %d (%v), want 25", version, err)
			}
			run.expect("record", run.state("a"), deadOn("S1"))
			run.lib.leaseNow = nil
			if ok, _, err := run.lib.ClaimRecheck(t.Context(), "n", time.Minute, time.Minute); !ok || err != nil {
				t.Fatalf("claim after migration: %v %v", ok, err)
			}
		})
	}
}
