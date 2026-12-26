package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/playback"
)

// counted wraps the fixture's pass so the test sees every stored read.
func (f *upkeepFixture) counted(reads *atomic.Int32, held *atomic.Bool) pinUpkeep {
	u := f.pass()
	last, attempted := u.last, u.attempted
	u.last = func(ctx context.Context) (time.Time, error) { reads.Add(1); return last(ctx) }
	u.attempted = func(ctx context.Context) (time.Time, error) { reads.Add(1); return attempted(ctx) }
	u.heldBack = held
	return u
}

// sleep is one sleep of the schedule: its timer's wait (zero: none) and
// whether a wake was already pending as it went to sleep.
type sleep struct {
	wait  time.Duration
	woken bool
}

// loop runs the schedule with timers the test fires; it returns each sleep
// and a function that fires the timer it sleeps on.
func (f *upkeepFixture) loop(t *testing.T, u pinUpkeep, wake *pinUpkeepWake) (<-chan sleep, func()) {
	t.Helper()
	slept := make(chan sleep, 64)
	fire := make(chan chan time.Time, 64)
	u.arm = func(time.Duration) (<-chan time.Time, func() bool) {
		c := make(chan time.Time, 1)
		fire <- c
		return c, func() bool { return true }
	}
	u.asleep = func(d time.Duration) {
		wake.mu.Lock()
		woken := wake.ch == nil // poked since the loop took its wake
		wake.mu.Unlock()
		slept <- sleep{d, woken}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { u.run(ctx, wake, func(error) {}); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return slept, func() {
		t.Helper()
		select {
		case c := <-fire:
			c <- time.Time{}
		default:
			t.Fatal("no timer to fire")
		}
	}
}

func nextSleep(t *testing.T, slept <-chan sleep) sleep {
	t.Helper()
	select {
	case s := <-slept:
		return s
	case <-time.After(30 * time.Second):
		t.Fatal("did not settle")
		return sleep{}
	}
}

// The schedule sleeps with no timer unless a pass is due later or held
// back; a pass due later arms one deadline at the day's end, and only a due
// pass held back by playback arms the short retry. Each row runs the loop.
func TestPinUpkeepSchedule(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setup    func(*upkeepFixture)
		wait     time.Duration // zero: no timer
		heldBack bool
		passes   int // provider reads
		reads    bool
	}{
		{"disabled", func(f *upkeepFixture) { f.enabled.Store(false); f.savedAt = f.now }, 0, false, 0, false},
		{"not leading", func(f *upkeepFixture) { f.epoch.Store(0) }, 0, false, 0, false},
		{"no eligible pins, nothing stored", func(f *upkeepFixture) { f.pinList = f.pinList[3:] }, 0, false, 0, true},
		{"no eligible pins, results stored", func(f *upkeepFixture) {
			f.pinList, f.savedAt = f.pinList[3:], f.now.Add(-time.Hour)
		}, 0, false, 0, true},
		{"no eligible pins, results stored, playback", func(f *upkeepFixture) {
			f.pinList, f.savedAt = f.pinList[3:], f.now.Add(-time.Hour)
			f.busy.Store(true)
		}, pinUpkeepRetry, true, 0, true},
		{"not due", func(f *upkeepFixture) { f.attempted = f.now.Add(-time.Hour) }, 23 * time.Hour, false, 0, true},
		{"due", func(*upkeepFixture) {}, pinUpkeepEvery, false, 1, true},
		{"due and blocked by playback", func(f *upkeepFixture) { f.busy.Store(true) }, pinUpkeepRetry, true, 0, true},
		{"aborted after its claim", func(f *upkeepFixture) { f.saveErr = errors.New("disk full") }, pinUpkeepEvery, false, 1, true},
		{"due on another node first", func(f *upkeepFixture) {
			f.beforeClaim = func() { f.attempted = f.now.Add(-time.Minute) }
		}, pinUpkeepEvery - time.Minute, false, 0, true},
		{"claim fails", func(f *upkeepFixture) { f.claimErr = errors.New("database unreachable") }, pinUpkeepRecover, false, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpkeepFixture(t, map[string]int{"key-a": 3})
			tc.setup(f)
			var reads atomic.Int32
			var held atomic.Bool
			var wake pinUpkeepWake
			slept, _ := f.loop(t, f.counted(&reads, &held), &wake)
			s := nextSleep(t, slept)
			if s.wait != tc.wait || held.Load() != tc.heldBack || s.woken {
				t.Fatalf("slept %+v held back %v, want %v %v", s, held.Load(), tc.wait, tc.heldBack)
			}
			if got := len(f.rd.seen()); (got > 0) != (tc.passes > 0) {
				t.Fatalf("provider reads %v", f.rd.seen())
			}
			if (reads.Load() > 0) != tc.reads {
				t.Fatalf("%d stored reads", reads.Load())
			}
		})
	}
}

// A stored record or the playback admissions that cannot be read are
// retried after one, two, four, eight and sixteen minutes; then the schedule waits for a wake with no
// timer, and a wake starts a fresh count. A held-back pass is never
// counted as a failure.
func TestPinUpkeepReadFailureIsFinite(t *testing.T) {
	unreachable := errors.New("database unreachable")
	for _, tc := range []struct {
		name  string
		setup func(*upkeepFixture, *pinUpkeep)
	}{
		{"attempt record", func(_ *upkeepFixture, u *pinUpkeep) {
			u.attempted = func(context.Context) (time.Time, error) { return time.Time{}, unreachable }
		}},
		{"last results", func(f *upkeepFixture, u *pinUpkeep) {
			f.pinList = f.pinList[3:]
			u.last = func(context.Context) (time.Time, error) { return time.Time{}, unreachable }
		}},
		{"claim", func(f *upkeepFixture, _ *pinUpkeep) { f.claimErr = unreachable }},
		{"playback admissions", func(_ *upkeepFixture, u *pinUpkeep) {
			u.busy = func(ctx context.Context) (bool, error) { return playbackBusy(ctx, fakeAdmission{err: unreachable}) }
		}},
		{"playback admissions before clearing", func(f *upkeepFixture, u *pinUpkeep) {
			// No eligible pins, old results stored: the first lookup of
			// each look succeeds, the one just before clearing fails.
			f.pinList = f.pinList[3:]
			f.savedAt = f.now.Add(-time.Hour)
			var calls atomic.Int32
			u.busy = func(ctx context.Context) (bool, error) {
				if calls.Add(1)%2 == 1 {
					return false, nil
				}
				return playbackBusy(ctx, fakeAdmission{err: unreachable})
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpkeepFixture(t, map[string]int{"key-a": 3})
			u := f.pass()
			var held atomic.Bool
			u.heldBack = &held
			tc.setup(f, &u)
			var wake pinUpkeepWake
			slept, fire := f.loop(t, u, &wake)
			want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 0}
			for round := range 2 {
				for i, w := range want {
					if s := nextSleep(t, slept); s.wait != w || held.Load() {
						t.Fatalf("round %d sleep %d: %+v held back %v, want %v", round, i, s, held.Load(), w)
					}
					if w > 0 {
						fire()
					}
				}
				wake.poke()
			}
		})
	}
}

// A stream that ends while a due pass is deciding it was held back still
// wakes the schedule at once.
func TestPinUpkeepStopDuringCheckWakes(t *testing.T) {
	f := newUpkeepFixture(t, map[string]int{"key-a": 3})
	f.busy.Store(true)
	u := f.pass()
	var held atomic.Bool
	u.heldBack = &held
	var wake pinUpkeepWake
	onStop := wakeWhenPlaybackEnds(&held, &wake)
	attempted := u.attempted
	var calls atomic.Int32
	u.attempted = func(ctx context.Context) (time.Time, error) {
		if calls.Add(1) == 2 { // the read after the pass saw playback
			f.busy.Store(false)
			onStop(playback.Event{Kind: "stop"})
		}
		return attempted(ctx)
	}
	slept, _ := f.loop(t, u, &wake)
	if s := nextSleep(t, slept); s.wait != pinUpkeepRetry || !s.woken {
		t.Fatalf("held back: %+v, want the retry with the stream end pending", s)
	}
	if s := nextSleep(t, slept); s.wait != pinUpkeepEvery || len(f.rd.seen()) == 0 {
		t.Fatalf("after the stream ended: %+v, provider reads %v", s, f.rd.seen())
	}
}

// The loop runs once when it starts (gaining leadership), sleeps on the
// one deadline it was given, runs again on a wake and makes no read while
// it sleeps. A stream ending on this node wakes a held-back pass early.
func TestPinUpkeepWakes(t *testing.T) {
	f := newUpkeepFixture(t, map[string]int{"key-a": 3})
	f.busy.Store(true)
	var reads atomic.Int32
	var held atomic.Bool
	var wake pinUpkeepWake
	slept, _ := f.loop(t, f.counted(&reads, &held), &wake)
	next := func() time.Duration { t.Helper(); return nextSleep(t, slept).wait }
	onStop := wakeWhenPlaybackEnds(&held, &wake)

	if d := next(); d != pinUpkeepRetry || !held.Load() {
		t.Fatalf("held back by playback: slept %v held %v", d, held.Load())
	}
	n := reads.Load()
	onStop(playback.Event{Kind: "start"}) // not an end
	f.busy.Store(false)
	onStop(playback.Event{Kind: "stop"})
	if d := next(); d != pinUpkeepEvery || len(f.rd.seen()) == 0 {
		t.Fatalf("after the stream ended: slept %v, provider reads %v", d, f.rd.seen())
	}
	if held.Load() {
		t.Fatal("still held back")
	}
	if len(slept) != 0 || reads.Load() == n {
		t.Fatal("woken without a stream ending, or not read after it")
	}

	// Disabled: the next wake arms nothing, and a stream ending no longer wakes it.
	f.enabled.Store(false)
	wake.poke() // a settings change
	if d := next(); d != 0 {
		t.Fatalf("disabled: slept %v", d)
	}
	n = reads.Load()
	// The loop sleeps on this wake; onStop pokes, if at all, before it
	// returns.
	pending := wake.next()
	onStop(playback.Event{Kind: "stop"})
	select {
	case <-pending:
		t.Fatal("woke for a stream ending with nothing held back")
	default:
	}
	if reads.Load() != n {
		t.Fatalf("read %d times while idle", reads.Load()-n)
	}
}
