package vault

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// leaseCounter counts the walk's lease statements, listings and reads, and
// can fail claims and listings.
type leaseCounter struct {
	*library
	claims, stamps, releases, lists, gets atomic.Int32
	claimErr, listErr                     error
}

func (c *leaseCounter) ClaimRecheck(ctx context.Context, node string, hold, pace time.Duration) (bool, time.Duration, error) {
	c.claims.Add(1)
	if c.claimErr != nil {
		return false, 0, c.claimErr
	}
	return c.library.ClaimRecheck(ctx, node, hold, pace)
}

func (c *leaseCounter) StampRecheck(ctx context.Context, node string, hold time.Duration) (bool, error) {
	c.stamps.Add(1)
	return c.library.StampRecheck(ctx, node, hold)
}

func (c *leaseCounter) ReleaseRecheck(ctx context.Context, node string) error {
	c.releases.Add(1)
	return c.library.ReleaseRecheck(ctx, node)
}

func (c *leaseCounter) StaleDead(ctx context.Context, after Key, limit int) ([]Entry, error) {
	c.lists.Add(1)
	if c.listErr != nil {
		return nil, c.listErr
	}
	return c.library.StaleDead(ctx, after, limit)
}

func (c *leaseCounter) Get(ctx context.Context, k Key) (*Record, error) {
	c.gets.Add(1)
	return c.library.Get(ctx, k)
}

func (c *leaseCounter) counts() string {
	return fmt.Sprintf("claims=%d stamps=%d releases=%d lists=%d reads=%d", c.claims.Load(), c.stamps.Load(), c.releases.Load(), c.lists.Load(), c.gets.Load())
}

// counted is a rechecker on run's vault and clock whose store counts what
// it does; v nil gives it no verifier.
func (run *recheckRun) counted(v Verifier, scope func() (string, bool)) (*Rechecker, *leaseCounter) {
	c := &leaseCounter{library: run.lib}
	if scope == nil {
		scope = func() (string, bool) { return run.scope, run.locked }
	}
	r := NewRechecker(c, v, scope, nil)
	r.now = func() time.Time { return run.now }
	run.t.Cleanup(r.Close)
	return r, c
}

// drive steps r until it idles, moving the clock by every pause it asks
// for; a walk that never idles fails.
func (run *recheckRun) drive(r *Rechecker) {
	run.t.Helper()
	for range 200 {
		wait, idle := r.step(run.t.Context())
		if idle {
			return
		}
		run.now = run.now.Add(wait)
	}
	run.t.Fatalf("the walk never goes idle; checks %q", run.v.seen())
}

// A walk ends: one pass over the stale records and, if any was left
// unsettled, one retry pass an hour after the first began; then it gives
// the walk back and idles, whatever is still unsettled, which is left as
// it was for the next start or provider change.
func TestRecheckEndsAfterOneRetryPass(t *testing.T) {
	for _, tc := range []struct {
		name        string
		prep        func(run *recheckRun)
		noVerifier  bool
		checks      string // the verifier's checks, record a's article each
		state       string
		reads, puts int32 // reads of the stored copy, stamps of a check
	}{
		{name: "whole: settled in the first pass", checks: "a@x", state: wholeNow, reads: 1, puts: 1},
		{name: "missing: settled in the first pass", prep: func(run *recheckRun) { run.v.answers["a@x"] = errMissing },
			checks: "a@x", state: deadOn("S2"), reads: 1, puts: 1},
		{name: "a transient failure: the retry settles it", prep: func(run *recheckRun) {
			run.v.answers["a@x"] = context.DeadlineExceeded
			run.v.during = func() { run.v.answers["a@x"] = nil; run.v.during = nil }
		}, checks: "a@x a@x", state: wholeNow, reads: 2, puts: 2},
		{name: "times out every time", prep: func(run *recheckRun) { run.v.answers["a@x"] = context.DeadlineExceeded },
			checks: "a@x a@x", state: deadOn("S1"), reads: 2, puts: 2},
		{name: "verification unavailable", noVerifier: true, state: deadOn("S1"), reads: 2, puts: 2},
		{name: "stored payload missing", prep: func(run *recheckRun) {
			if _, err := run.db.ExecContext(run.t.Context(), `UPDATE vault_releases SET len=len+1000000 WHERE key=?`, run.keys["a"]); err != nil {
				run.t.Fatal(err)
			}
			run.lib.DropCache()
		}, state: deadOn("S1"), reads: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newRecheckRun(t)
			run.add("a", "S1", 10)
			if tc.prep != nil {
				tc.prep(run)
			}
			var v Verifier = run.v
			if tc.noVerifier {
				v = nil
			}
			r, c := run.counted(v, nil)
			began := run.now
			run.drive(r)
			run.expect("checks", run.v.seen(), tc.checks)
			run.expect("record", run.state("a"), tc.state)
			if got := c.gets.Load(); got != tc.reads {
				t.Fatalf("%d reads of the stored copy, want %d", got, tc.reads)
			}
			if got := c.stamps.Load(); got != tc.puts {
				t.Fatalf("%d checks begun, want %d", got, tc.puts)
			}
			if holder, _ := run.holder(); holder != "" {
				t.Fatalf("the walk is still held by %q", holder)
			}
			if tc.reads == 2 && run.now.Sub(began) < time.Hour {
				t.Fatalf("the retry pass began %v after the first, before the hour", run.now.Sub(began))
			}
		})
	}
}

// A provider lockout parks the walk with no timer and, on a node that
// does not hold the walk, no statement at all; a node that holds it gives
// it back once and keeps its place for when the lockout clears.
func TestRecheckLockoutParksTheWalk(t *testing.T) {
	t.Run("locked at startup", func(t *testing.T) {
		run := newRecheckRun(t)
		run.add("a", "S1", 10)
		run.locked = true
		r, c := run.counted(run.v, nil)
		for range 3 {
			if wait, idle := r.step(t.Context()); !idle {
				t.Fatalf("locked step: wait %v, not idle", wait)
			}
		}
		run.expect("statements", c.counts(), "claims=0 stamps=0 releases=0 lists=0 reads=0")
		run.expect("checks", run.v.seen(), "")
	})
	t.Run("locked, another node holds the walk", func(t *testing.T) {
		run := newRecheckRun(t)
		run.add("a", "S1", 10)
		if _, err := run.db.ExecContext(t.Context(), `UPDATE vault_recheck_lease SET node_id='other', expires_at=? WHERE id=1`, run.now.Add(time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		run.locked = true
		r, c := run.counted(run.v, nil)
		if wait, idle := r.step(t.Context()); !idle {
			t.Fatalf("locked step: wait %v, not idle", wait)
		}
		run.expect("statements", c.counts(), "claims=0 stamps=0 releases=0 lists=0 reads=0")
		if holder, _ := run.holder(); holder != "other" {
			t.Fatalf("holder %q", holder)
		}
	})
	t.Run("no providers to speak for, nothing held", func(t *testing.T) {
		run := newRecheckRun(t)
		run.add("a", "S1", 10)
		r, c := run.counted(run.v, func() (string, bool) { return "", false })
		if _, idle := r.step(t.Context()); !idle {
			t.Fatal("not idle")
		}
		run.expect("statements", c.counts(), "claims=0 stamps=0 releases=0 lists=0 reads=0")
	})
	t.Run("nothing stale", func(t *testing.T) {
		run := newRecheckRun(t)
		r, c := run.counted(run.v, nil)
		if _, idle := r.step(t.Context()); !idle {
			t.Fatal("not idle")
		}
		run.expect("statements", c.counts(), "claims=1 stamps=0 releases=1 lists=1 reads=0")
		if _, idle := r.step(t.Context()); !idle {
			t.Fatal("not idle")
		}
		run.expect("statements again", c.counts(), "claims=2 stamps=0 releases=2 lists=2 reads=0")
	})
	t.Run("the holder is locked out", func(t *testing.T) {
		run := newRecheckRun(t)
		run.add("a", "S1", 10)
		run.add("b", "S1", 11)
		run.v.answers["a@x"], run.v.answers["b@x"] = errMissing, errMissing
		order := strings.Fields(run.inKeyOrder("a", "b"))
		r, c := run.counted(run.v, nil)
		if _, idle := r.step(t.Context()); idle {
			t.Fatal("idle after the first check")
		}
		cursor, pass := r.cursor, r.pass
		run.locked = true
		for range 3 {
			if wait, idle := r.step(t.Context()); !idle {
				t.Fatalf("locked holder: wait %v, not idle", wait)
			}
		}
		run.expect("statements", c.counts(), "claims=1 stamps=1 releases=1 lists=1 reads=1")
		if holder, _ := run.holder(); holder != "" {
			t.Fatalf("still held by %q", holder)
		}
		if r.cursor != cursor || r.pass != pass {
			t.Fatalf("place lost: cursor %q pass %q, was %q %q", r.cursor, r.pass, cursor, pass)
		}
		run.locked = false
		run.now = run.now.Add(time.Hour / recheckPerHour)
		run.drive(r)
		run.expect("checks", run.v.seen(), strings.Join(order, " "))
	})
}

// A lease or listing error ends the walk: it gives the walk back if it
// holds it and idles until the next start or provider change, instead of
// trying again for ever.
func TestRecheckEndsTheWalkOnAnError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prep   func(c *leaseCounter)
		counts string
	}{
		{name: "claim fails", prep: func(c *leaseCounter) { c.claimErr = errors.New("db down") }, counts: "claims=1 stamps=0 releases=0 lists=0 reads=0"},
		{name: "listing fails", prep: func(c *leaseCounter) { c.listErr = errors.New("db down") }, counts: "claims=1 stamps=0 releases=1 lists=1 reads=0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newRecheckRun(t)
			run.add("a", "S1", 10)
			r, c := run.counted(run.v, nil)
			tc.prep(c)
			if wait, idle := r.step(t.Context()); !idle {
				t.Fatalf("after the error: wait %v, not idle", wait)
			}
			run.expect("statements", c.counts(), tc.counts)
			if holder, _ := run.holder(); holder != "" {
				t.Fatalf("still held by %q", holder)
			}
		})
	}
}

// Every node that wants the walk ends: one waits while another holds it,
// then does its own bounded walk once it is free, and both go idle.
func TestRecheckEveryContenderFinishes(t *testing.T) {
	run := newRecheckRun(t)
	run.add("a", "S1", 10)
	run.v.answers["a@x"] = context.DeadlineExceeded // never settles
	first, _ := run.counted(run.v, nil)
	second, _ := run.counted(run.v, nil)
	if _, idle := first.step(t.Context()); idle {
		t.Fatal("first node idle at once")
	}
	if wait, idle := second.step(t.Context()); idle || wait != recheckOwnerRetry {
		t.Fatalf("second node while the first holds the walk: wait %v idle %v", wait, idle)
	}
	run.drive(first)
	run.expect("checks by the first node", run.v.seen(), "a@x a@x")
	run.drive(second)
	run.expect("checks in all", run.v.seen(), "a@x a@x a@x a@x")
	if holder, _ := run.holder(); holder != "" {
		t.Fatalf("still held by %q", holder)
	}
}

// A parked walk is woken only once no provider is locked out, and only
// while it is parked: a wake while still locked out, before any walk or
// after a walk has ended does nothing. Woken, it carries on from where it
// stood.
func TestRecheckWakeAfterLockout(t *testing.T) {
	run := newRecheckRun(t)
	run.add("a", "S1", 10)
	run.add("b", "S1", 11)
	run.v.answers["a@x"], run.v.answers["b@x"] = errMissing, errMissing
	order := strings.Fields(run.inKeyOrder("a", "b"))
	reads := 0
	clearsAt := 0 // the scope read at which a lockout clears (0: never)
	scope := func() (string, bool) {
		reads++
		return run.scope, run.locked && (clearsAt == 0 || reads < clearsAt)
	}
	r, c := run.counted(run.v, scope)
	r.start.Do(func() { close(r.done) }) // the test steps the walk: a kick only marks it woken
	woken := func() bool {
		select {
		case <-r.kick:
			return true
		default:
			return false
		}
	}
	r.WakeAfterLockout()
	if woken() {
		t.Fatal("woken before any walk")
	}
	if _, idle := r.step(t.Context()); idle {
		t.Fatal("idle after the first check")
	}
	run.locked = true
	if _, idle := r.step(t.Context()); !idle {
		t.Fatal("not parked by the lockout")
	}
	r.WakeAfterLockout()
	if woken() {
		t.Fatal("woken while still locked out")
	}
	run.locked = false
	r.WakeAfterLockout()
	if !woken() {
		t.Fatal("not woken once the lockout cleared")
	}
	r.WakeAfterLockout()
	if woken() {
		t.Fatal("woken twice for one lockout")
	}
	run.now = run.now.Add(time.Hour / recheckPerHour)
	run.drive(r)
	run.expect("checks", run.v.seen(), strings.Join(order, " "))
	r.WakeAfterLockout()
	if woken() {
		t.Fatal("a finished walk woken")
	}
	run.expect("statements", c.counts(), "claims=3 stamps=2 releases=2 lists=3 reads=2")

	// A lockout that clears between the step's reading and its parking is
	// not missed: the step carries on.
	run.setScope("S3")
	run.add("c", "S1", 12)
	run.locked, reads, clearsAt = true, 0, 2
	if _, idle := r.step(t.Context()); idle {
		t.Fatal("parked although the lockout had cleared")
	}
}

// Woken early, within the pace or during the hour before the retry pass,
// the walk keeps what is left of its pause and its one retry: it still ends
// after two passes. (A same-scope kick is a wake, not a new walk.)
func TestRecheckWakesKeepTheRetry(t *testing.T) {
	run := newRecheckRun(t)
	run.add("a", "S1", 10)
	run.add("b", "S1", 11)
	run.v.answers["a@x"], run.v.answers["b@x"] = context.DeadlineExceeded, context.DeadlineExceeded
	r, _ := run.counted(run.v, nil)
	hourWaits, ended := 0, false
	for range 200 {
		wait, idle := r.step(t.Context())
		for range 2 { // woken before the pause ends: the clock has not moved
			if idle {
				break
			}
			if wait > time.Hour/recheckPerHour {
				hourWaits++
			}
			wait, idle = r.step(t.Context())
		}
		if ended = idle; ended {
			break
		}
		run.now = run.now.Add(wait)
	}
	if !ended {
		t.Fatalf("the walk never ends; checks %q", run.v.seen())
	}
	walk := run.inKeyOrder("a", "b")
	run.expect("checks", run.v.seen(), walk+" "+walk)
	if hourWaits == 0 {
		t.Fatal("no wait for the retry pass")
	}
	if holder, _ := run.holder(); holder != "" {
		t.Fatalf("still held by %q", holder)
	}
}

// With no provider left (an empty scope) the walk ends, as it does at the
// end of its passes: restoring the same providers later starts a new walk
// from the first record with its own retry, not the old walk's cursor.
func TestRecheckEmptyScopeEndsTheWalk(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before int // checks before every provider is removed
	}{
		{name: "during the first pass", before: 1},
		{name: "during the retry pass", before: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newRecheckRun(t)
			run.add("a", "S1", 10)
			run.add("b", "S1", 11)
			run.v.answers["a@x"], run.v.answers["b@x"] = context.DeadlineExceeded, context.DeadlineExceeded
			r, c := run.counted(run.v, nil)
			for len(strings.Fields(run.v.seen())) < tc.before {
				wait, idle := r.step(t.Context())
				if idle {
					t.Fatalf("idle after %q", run.v.seen())
				}
				run.now = run.now.Add(wait)
			}
			before, providers := run.v.seen(), run.scope
			run.scope = ""
			if _, idle := r.step(t.Context()); !idle {
				t.Fatal("still walking with no provider")
			}
			if holder, _ := run.holder(); holder != "" {
				t.Fatalf("still held by %q", holder)
			}
			releases := c.releases.Load()
			run.scope = providers // the same providers again
			run.drive(r)
			walk := run.inKeyOrder("a", "b")
			run.expect("checks after the providers came back", strings.TrimSpace(strings.TrimPrefix(run.v.seen(), before)), walk+" "+walk)
			if releases != 1 {
				t.Fatalf("%d releases when the providers went, want 1", releases)
			}
		})
	}
	t.Run("parked, then no provider", func(t *testing.T) {
		run := newRecheckRun(t)
		run.add("a", "S1", 10)
		r, c := run.counted(run.v, nil)
		run.locked = true
		if _, idle := r.step(t.Context()); !idle || !r.Parked() {
			t.Fatal("not parked by the lockout")
		}
		run.scope, run.locked = "", false // every provider removed
		if _, idle := r.step(t.Context()); !idle || r.Parked() {
			t.Fatalf("idle %v parked %v with no provider", idle, r.Parked())
		}
		run.expect("statements", c.counts(), "claims=0 stamps=0 releases=0 lists=0 reads=0")
	})
}
