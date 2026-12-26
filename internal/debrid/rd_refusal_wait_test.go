package debrid

import (
	"context"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/store"
)

// rdTestClock is the injected clock of Real-Debrid add waits and marks.
type rdTestClock struct {
	mu sync.Mutex
	at time.Time
}

func newRDTestClock(p *accountPacer) *rdTestClock {
	// Start at the wall clock so marks read through answer lookups that use
	// the wall clock stay consistent; only this clock moves afterwards.
	c := &rdTestClock{at: time.Now().Truncate(time.Second)}
	p.rdNow = c.now
	return c
}

func (c *rdTestClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *rdTestClock) set(at time.Time) {
	c.mu.Lock()
	c.at = at
	c.mu.Unlock()
}

// rdWaitOutcome is what an add on the account gets at the current time:
// admitted, or waiting until a time.
func rdWaitOutcome(t *testing.T, p *accountPacer, kind func() (bool, bool)) (bool, time.Time) {
	t.Helper()
	play, background := kind()
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole)
	if play {
		ctx = core.WithExplicitPlay(t.Context())
	}
	if background {
		ctx = core.WithNextEpisodePreparation(ctx, core.EpisodeKey(1, 1, 1), func() bool { return true })
	}
	_, release, err := p.reserve(ctx, true)
	if err == nil {
		release()
		return true, time.Time{}
	}
	if !errors.Is(err, errRDAddPaused) || !errors.Is(err, core.ErrDebridThrottled) || errors.Is(err, ErrBlocked) {
		t.Fatalf("add during a wait: %v, want a retryable account wait", err)
	}
	return false, core.SourceRetryAt(err)
}

func plainAdd() (bool, bool)      { return false, false }
func playAdd() (bool, bool)       { return true, false }
func backgroundAdd() (bool, bool) { return false, true }

// The wait ladder, step by step: a refusal with the account open marks its
// release and waits 2 minutes; refusals during a wait change nothing; a
// refused first try after a wait waits 5, then 15 minutes, and stays at 15;
// a success resets the ladder; two quiet hours do too.
func TestRDRefusalWaitLadder(t *testing.T) {
	type step struct {
		at      time.Duration // from the start
		refuse  string        // hash refused; "" with ok=true is a success
		ok      bool
		marked  bool
		waitFor time.Duration // the wait in force after the step, from its time; 0 = none started now
		probe   func() (bool, bool)
		admit   bool // the probe's outcome when probe is set
	}
	h := hashN
	cases := []struct {
		name  string
		steps []step
	}{
		{"single refusal", []step{
			{at: 0, refuse: h(1), marked: true, waitFor: 2 * time.Minute},
			{at: time.Minute, probe: plainAdd, admit: false},
			{at: 2*time.Minute - time.Second, probe: backgroundAdd, admit: false},
			{at: 2 * time.Minute, probe: plainAdd, admit: true},
		}},
		{"refusals during a wait change nothing", []step{
			{at: 0, refuse: h(1), marked: true, waitFor: 2 * time.Minute},
			{at: 2 * time.Second, refuse: h(2), waitFor: 2*time.Minute - 2*time.Second},
			{at: 90 * time.Second, refuse: h(3), waitFor: 30 * time.Second},
			{at: 2 * time.Minute, probe: plainAdd, admit: true},
		}},
		{"refused tries climb to 15 minutes and stay", []step{
			{at: 0, refuse: h(1), marked: true, waitFor: 2 * time.Minute},
			{at: 2 * time.Minute, refuse: h(2), waitFor: 5 * time.Minute},
			{at: 6 * time.Minute, probe: plainAdd, admit: false},
			{at: 7 * time.Minute, refuse: h(3), waitFor: 15 * time.Minute},
			{at: 22 * time.Minute, refuse: h(4), waitFor: 15 * time.Minute},
			{at: 37 * time.Minute, refuse: h(5), waitFor: 15 * time.Minute},
		}},
		{"accepted try resets the ladder", []step{
			{at: 0, refuse: h(1), marked: true, waitFor: 2 * time.Minute},
			{at: 2 * time.Minute, refuse: h(2), waitFor: 5 * time.Minute},
			{at: 7 * time.Minute, ok: true},
			{at: 7*time.Minute + time.Second, refuse: h(3), marked: true, waitFor: 2 * time.Minute},
		}},
		{"just under two hours still escalates", []step{
			{at: 0, refuse: h(1), marked: true, waitFor: 2 * time.Minute},
			{at: 2*time.Hour - time.Second, refuse: h(2), waitFor: 5 * time.Minute},
		}},
		{"quiet hours reset the ladder", []step{
			{at: 0, refuse: h(1), marked: true, waitFor: 2 * time.Minute},
			{at: 2 * time.Hour, refuse: h(2), marked: true, waitFor: 2 * time.Minute},
			{at: 4*time.Hour + time.Second, refuse: h(3), marked: true, waitFor: 2 * time.Minute},
		}},
		{"play may try during the first wait only", []step{
			{at: 0, refuse: h(1), marked: true, waitFor: 2 * time.Minute},
			{at: time.Second, probe: playAdd, admit: true},
			{at: 2 * time.Second, probe: backgroundAdd, admit: false},
			{at: 3 * time.Second, refuse: h(2), waitFor: 2*time.Minute - 3*time.Second},
			{at: 2 * time.Minute, refuse: h(3), waitFor: 5 * time.Minute},
			{at: 3 * time.Minute, probe: playAdd, admit: false},
		}},
		{"accepted play during the first wait resets the ladder", []step{
			{at: 0, refuse: h(1), marked: true, waitFor: 2 * time.Minute},
			{at: time.Second, probe: playAdd, admit: true},
			{at: time.Second, ok: true},
			{at: 2 * time.Second, probe: playAdd, admit: true},
			{at: 3 * time.Second, probe: plainAdd, admit: false},
			{at: 2 * time.Minute, refuse: h(2), marked: true, waitFor: 2 * time.Minute},
		}},
	}
	for _, durable := range []bool{false, true} {
		for _, tc := range cases {
			t.Run(map[bool]string{false: "memory/", true: "database/"}[durable]+tc.name, func(t *testing.T) {
				p := &accountPacer{kind: "realdebrid"}
				if durable {
					p = (&accountPaces{answers: &answerStore{db: store.OpenTest(t)}}).forAccount("realdebrid", testKey, nil)
				}
				clock := newRDTestClock(p)
				start := clock.now()
				var until time.Time
				for i, s := range tc.steps {
					now := start.Add(s.at)
					clock.set(now)
					switch {
					case s.probe != nil:
						if admitted, until := rdWaitOutcome(t, p, s.probe); admitted != s.admit {
							t.Fatalf("step %d: admitted=%v (wait until +%v), want %v", i, admitted, until.Sub(start), s.admit)
						}
					case s.ok:
						if err := p.noteRDAddSuccess(t.Context(), until); err != nil {
							t.Fatal(err)
						}
					default:
						marked, started, end, err := p.noteRDAddDecline(t.Context(), now, s.refuse, admission{})
						until = end
						if err != nil {
							t.Fatal(err)
						}
						// A refusal starts a wait when it marks (account open) or is a refused try (5 or 15 minutes).
						wantStarted := s.marked || s.waitFor >= 5*time.Minute
						if marked != s.marked || started != wantStarted || !until.Equal(now.Add(s.waitFor)) {
							t.Fatalf("step %d: marked=%v started=%v wait %v, want marked=%v started=%v wait %v", i, marked, started, until.Sub(now), s.marked, wantStarted, s.waitFor)
						}
						got := p.answer(t.Context(), answerKey{hash: s.refuse}, now).verdict == answerBlockedHash
						if got != s.marked {
							t.Fatalf("step %d: release marked=%v, want %v", i, got, s.marked)
						}
					}
				}
			})
		}
	}
}

// An add during a wait is told when the wait ends.
func TestRDRefusalWaitExposesItsEnd(t *testing.T) {
	p := &accountPacer{kind: "realdebrid"}
	clock := newRDTestClock(p)
	until := clock.now().Add(2 * time.Minute)
	_, _, _, err := p.noteRDAddDecline(t.Context(), clock.now(), hashN(1), admission{})
	if err != nil {
		t.Fatal(err)
	}
	if admitted, at := rdWaitOutcome(t, p, plainAdd); admitted || !at.Equal(until) {
		t.Fatalf("admitted=%v, retry at %v, want the wait's end %v", admitted, at, until)
	}
}

// A release's mark: a few hours on the first refusal, a day when it is
// refused again on a later day, then a week; refusals the same day keep
// the level. Each refusal here starts its own wait (the ladder is reset by
// a success in between).
func TestRDRefusalMarkGrowsByDay(t *testing.T) {
	cases := []struct {
		name  string
		at    []time.Duration
		final time.Duration // mark length set by the last refusal
	}{
		{"first refusal", []time.Duration{0}, 6 * time.Hour},
		{"same day again", []time.Duration{0, 7 * time.Hour}, 6 * time.Hour},
		{"just before a later day", []time.Duration{0, 12*time.Hour - time.Second}, 6 * time.Hour},
		{"later day", []time.Duration{0, 12 * time.Hour}, 24 * time.Hour},
		{"later day then same day", []time.Duration{0, 13 * time.Hour, 20 * time.Hour}, 24 * time.Hour},
		{"third day", []time.Duration{0, 13 * time.Hour, 40 * time.Hour}, 7 * 24 * time.Hour},
		{"capped at a week", []time.Duration{0, 13 * time.Hour, 40 * time.Hour, 9 * 24 * time.Hour}, 7 * 24 * time.Hour},
		{"forgotten after its memory", []time.Duration{0, 13 * time.Hour, 13*time.Hour + 8*24*time.Hour + time.Second}, 6 * time.Hour},
	}
	for _, durable := range []bool{false, true} {
		for _, tc := range cases {
			t.Run(map[bool]string{false: "memory/", true: "database/"}[durable]+tc.name, func(t *testing.T) {
				p := &accountPacer{kind: "realdebrid"}
				if durable {
					p = (&accountPaces{answers: &answerStore{db: store.OpenTest(t)}}).forAccount("realdebrid", testKey, nil)
				}
				clock := newRDTestClock(p)
				start := clock.now()
				var last time.Time
				for _, at := range tc.at {
					last = start.Add(at)
					clock.set(last)
					marked, _, until, err := p.noteRDAddDecline(t.Context(), last, hashN(7), admission{})
					if err != nil || !marked {
						t.Fatalf("refusal at +%v: marked=%v err=%v", at, marked, err)
					}
					if err := p.noteRDAddSuccess(t.Context(), until); err != nil {
						t.Fatal(err)
					}
				}
				key := answerKey{hash: hashN(7)}
				if p.answer(t.Context(), key, last.Add(tc.final-time.Second)).verdict != answerBlockedHash {
					t.Fatalf("mark ended before %v", tc.final)
				}
				if v := p.answer(t.Context(), key, last.Add(tc.final)).verdict; v != "" {
					t.Fatalf("mark still %q at %v", v, tc.final)
				}
			})
		}
	}
}

// The per-account history stays bounded: the oldest release is dropped.
func TestRDRefusalMarkHistoryBounded(t *testing.T) {
	p := &accountPacer{kind: "realdebrid"}
	clock := newRDTestClock(p)
	start := clock.now()
	for i := range 256 + 1 {
		at := start.Add(time.Duration(i) * 2 * time.Minute)
		_, _, until, err := p.noteRDAddDecline(t.Context(), at, fmt.Sprintf("%040x", i+1), admission{})
		if err != nil {
			t.Fatal(err)
		}
		if err := p.noteRDAddSuccess(t.Context(), until); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(p.rdAdds.Marks); n != 256 {
		t.Fatalf("history holds %d releases, want %d", n, 256)
	}
	for i, m := range p.rdAdds.Marks {
		if m.Hash != fmt.Sprintf("%040x", i+2) {
			t.Fatalf("history[%d] = %s", i, m.Hash)
		}
	}
	if _, _, _, err := p.noteRDAddDecline(t.Context(), start.Add(8*24*time.Hour+5*time.Minute), hashN(7), admission{}); err != nil {
		t.Fatal(err)
	}
	if len(p.rdAdds.Marks) != 255 || p.rdAdds.Marks[0].Hash != fmt.Sprintf("%040x", 4) {
		t.Fatal("lost a fresh mark while pruning")
	}
}

// The wait and the ladder survive a restart (they live in the database row
// today, and still do), and two accounts wait independently.
func TestRDRefusalWaitRestartAndAccounts(t *testing.T) {
	db := store.OpenTest(t)
	before := (&accountPaces{answers: &answerStore{db: db}}).forAccount("realdebrid", testKey, nil)
	clock := newRDTestClock(before)
	start := clock.now()
	if marked, _, _, err := before.noteRDAddDecline(t.Context(), start, hashN(1), admission{}); err != nil || !marked {
		t.Fatalf("first refusal: marked=%v err=%v", marked, err)
	}

	after := (&accountPaces{answers: &answerStore{db: db}}).forAccount("realdebrid", testKey, nil)
	after.rdNow = clock.now
	if admitted, until := rdWaitOutcome(t, after, plainAdd); admitted || !until.Equal(start.Add(2*time.Minute)) {
		t.Fatalf("after restart: admitted=%v until %v", admitted, until)
	}
	if after.answer(t.Context(), answerKey{hash: hashN(1)}, start).verdict != answerBlockedHash {
		t.Fatal("mark lost across restart")
	}
	clock.set(start.Add(2 * time.Minute))
	if marked, _, until, err := after.noteRDAddDecline(t.Context(), clock.now(), hashN(2), admission{}); err != nil || marked || !until.Equal(clock.now().Add(5*time.Minute)) {
		t.Fatalf("refused try after restart: marked=%v until %v err=%v", marked, until.Sub(clock.now()), err)
	}

	other := (&accountPaces{answers: &answerStore{db: db}}).forAccount("realdebrid", "other-key", nil)
	other.rdNow = clock.now
	if admitted, _ := rdWaitOutcome(t, other, plainAdd); !admitted {
		t.Fatal("another account waits for this one's refusal")
	}
	if marked, _, until, err := other.noteRDAddDecline(t.Context(), clock.now(), hashN(3), admission{}); err != nil || !marked || !until.Equal(clock.now().Add(2*time.Minute)) {
		t.Fatalf("other account's first refusal: marked=%v until %v err=%v", marked, until.Sub(clock.now()), err)
	}
}

func TestRDRefusalPlayLanes(t *testing.T) {
	for name, ctx := range map[string]context.Context{
		"default": t.Context(), "delivery": core.WithPlaybackDelivery(t.Context()),
		"playback": core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback),
		"rescue":   core.WithIndexerPurpose(t.Context(), core.IndexerPurposeRescue),
	} {
		t.Run(name, func(t *testing.T) {
			f, rd := newRefusingRD(t, hashN(1), hashN(2))
			newRDTestClock(rd.pace)
			acquireHoldRelease(t, t.Context(), rd, 1, ErrBlockedHash)
			acquireHoldRelease(t, ctx, rd, 2, errRDAddPaused)
			if f.addCount(hashN(2)) != 1 {
				t.Fatal("Play was held")
			}
			if marks := rd.pace.rdAdds.Marks; len(marks) != 1 || marks[0].Hash != hashN(1) {
				t.Fatal("Play refusal during the short wait changed release history")
			}
		})
	}
}

func TestRDBackgroundCannotHoldPlay(t *testing.T) {
	bg := core.WithNextEpisodePreparation(t.Context(), core.EpisodeKey(1, 1, 1), func() bool { return true })
	for _, second := range []bool{true, false} {
		t.Run(fmt.Sprintf("second background=%v", second), func(t *testing.T) {
			f, rd := newRefusingRD(t, hashN(1), hashN(2))
			c := newRDTestClock(rd.pace)
			start := c.now()
			acquireHoldRelease(t, bg, rd, 1, ErrBlockedHash)
			c.set(start.Add(2 * time.Minute))
			ctx := t.Context()
			if second {
				ctx = bg
			}
			acquireHoldRelease(t, ctx, rd, 2, ErrBlockedHash)
			c.set(start.Add(3 * time.Minute))
			acquireHoldRelease(t, core.WithExplicitPlay(t.Context()), rd, 3, nil)
			if f.addCount(hashN(3)) != 1 {
				t.Fatal("Play was held")
			}
		})
	}
}

// A locked account already on a foreground refusal ladder must not mark good
// releases when a background or prepare add arrives after a wait expires.
func TestRDBackgroundRefusalDuringActiveLadderDoesNotMark(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(map[bool]string{false: "memory", true: "database"}[durable], func(t *testing.T) {
			p := &accountPacer{kind: "realdebrid"}
			if durable {
				p = (&accountPaces{answers: &answerStore{db: store.OpenTest(t)}}).forAccount("realdebrid", testKey, nil)
			}
			clock := newRDTestClock(p)
			start := clock.now()

			// Rung 0 -> 1 via foreground refusal.
			marked, started, _, err := p.noteRDAddDecline(t.Context(), start, hashN(1), admission{})
			if err != nil || !marked || !started {
				t.Fatalf("initial foreground refusal: marked=%v started=%v err=%v", marked, started, err)
			}

			// After the 2m wait, a background refusal must start a 2m Play-open
			// wait without marking hashN(2) or advancing the ladder.
			t2 := start.Add(2 * time.Minute)
			clock.set(t2)
			marked, started, until, err := p.noteRDAddDecline(t.Context(), t2, hashN(2), admission{background: true})
			if err != nil || marked || !started || !until.Equal(t2.Add(2*time.Minute)) {
				t.Fatalf("background refusal at rung 1: marked=%v started=%v until=+%v err=%v", marked, started, until.Sub(t2), err)
			}
			if got := p.answer(t.Context(), answerKey{hash: hashN(2)}, t2).verdict; got != "" {
				t.Fatalf("background refusal falsely marked release: %q", got)
			}
			if admitted, _ := rdWaitOutcome(t, p, playAdd); !admitted {
				t.Fatal("background refusal blocked Play")
			}
			if admitted, _ := rdWaitOutcome(t, p, plainAdd); admitted {
				t.Fatal("background refusal did not hold non-Play adds")
			}

			// After that 2m wait, a foreground retry of hashN(2) must treat it
			// as a first retry (not a repeat), escalating to 5m without marking it.
			t4 := t2.Add(2 * time.Minute)
			clock.set(t4)
			marked, started, until, err = p.noteRDAddDecline(t.Context(), t4, hashN(2), admission{})
			if err != nil || marked || !started || !until.Equal(t4.Add(5*time.Minute)) {
				t.Fatalf("foreground retry after background refusal: marked=%v started=%v until=+%v err=%v", marked, started, until.Sub(t4), err)
			}
			if got := p.answer(t.Context(), answerKey{hash: hashN(2)}, t4).verdict; got != "" {
				t.Fatalf("first foreground retry of hashN(2) falsely marked release: %q", got)
			}
		})
	}
}

// A Play admitted during the first wait whose refusal arrives after the wait
// ended must not emit a stale past deadline.
func TestRDPlayRefusalArrivingAfterWaitDropsStaleDeadline(t *testing.T) {
	p := &accountPacer{kind: "realdebrid"}
	clock := newRDTestClock(p)
	start := clock.now()

	_, _, waitEnd, err := p.noteRDAddDecline(t.Context(), start, hashN(1), admission{})
	if err != nil {
		t.Fatal(err)
	}
	clock.set(start.Add(time.Minute + 59*time.Second))
	slot, release, err := p.reserve(core.WithExplicitPlay(t.Context()), true)
	if err != nil {
		t.Fatalf("Play during first wait: %v", err)
	}
	release()
	if !slot.duringWait || !slot.waitUntil.Equal(waitEnd) {
		t.Fatalf("slot = %+v, want duringWait=true waitUntil=%v", slot, waitEnd)
	}

	// Refusal arrives after waitEnd.
	late := waitEnd.Add(2 * time.Second)
	clock.set(late)
	marked, started, until, err := p.noteRDAddDecline(t.Context(), late, hashN(2), slot)
	if err != nil || marked || started || !until.IsZero() {
		t.Fatalf("late Play refusal: marked=%v started=%v until=%v err=%v", marked, started, until, err)
	}
	waitErr := p.rdAddWaiting(until)
	if !errors.Is(waitErr, errRDAddPaused) || !errors.Is(waitErr, core.ErrDebridThrottled) || !core.SourceRetryAt(waitErr).IsZero() {
		t.Fatalf("late Play waiting error = %v (retryAt=%v)", waitErr, core.SourceRetryAt(waitErr))
	}
}

// An in-flight refusal observing a skewed future deadline from another node
// must bound and persist the clamped deadline instead of returning it raw.
func TestRDRefusalDeclineBoundsSkewedWait(t *testing.T) {
	db := store.OpenTest(t)
	writer := (&accountPaces{answers: &answerStore{db: db}}).forAccount("realdebrid", testKey, nil)
	reader := (&accountPaces{answers: &answerStore{db: db}}).forAccount("realdebrid", testKey, nil)
	clock := newRDTestClock(reader)
	start := clock.now()

	if _, started, _, err := writer.noteRDAddDecline(t.Context(), start.Add(time.Hour), hashN(1), admission{}); err != nil || !started {
		t.Fatalf("skewed writer refusal: started=%v err=%v", started, err)
	}
	marked, started, until, err := reader.noteRDAddDecline(t.Context(), start, hashN(2), admission{})
	if err != nil || marked || started {
		t.Fatalf("reader in-flight refusal: marked=%v started=%v err=%v", marked, started, err)
	}
	want := start.Add(15 * time.Minute)
	if !until.Equal(want) {
		t.Fatalf("clamped deadline = +%v, want +%v", until.Sub(start), 15*time.Minute)
	}
	state, err := reader.readAddAdmission(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !state.Until.Equal(want) {
		t.Fatalf("persisted Until = +%v, want +%v", state.Until.Sub(start), 15*time.Minute)
	}
}

func TestRDOverlappingPlays(t *testing.T) {
	for _, durable := range []bool{false, true} {
		for _, successFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("database=%v/successFirst=%v", durable, successFirst), func(t *testing.T) {
				p := &accountPacer{kind: "realdebrid"}
				if durable {
					p = (&accountPaces{answers: &answerStore{db: store.OpenTest(t)}}).forAccount("realdebrid", testKey, nil)
				}
				c := newRDTestClock(p)
				ctx := core.WithExplicitPlay(t.Context())
				refuse := func(i int) {
					if _, started, _, err := p.noteRDAddDecline(ctx, c.now(), hashN(i), admission{}); err != nil || !started {
						t.Fatalf("refusal %d: started %v err %v", i, started, err)
					}
				}
				refuse(1)
				c.set(c.now().Add(2 * time.Minute))
				slot, release, err := p.reserve(ctx, true)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				_, other, err := p.reserve(ctx, true)
				if err != nil {
					t.Fatal(err)
				}
				defer other()
				success := func() {
					if err := p.noteRDAddSuccess(ctx, slot.waitUntil); err != nil {
						t.Fatal(err)
					}
				}
				if successFirst {
					success()
					refuse(2)
				} else {
					refuse(2)
					success()
				}
				admitted, until := rdWaitOutcome(t, p, playAdd)
				if admitted != successFirst || !successFirst && !until.Equal(c.now().Add(5*time.Minute)) {
					t.Fatalf("Play admitted %v until %v", admitted, until)
				}
				if !successFirst {
					// The late success must also leave the next step intact.
					c.set(until)
					refuse(3)
					if admitted, end := rdWaitOutcome(t, p, playAdd); admitted || !end.Equal(until.Add(15*time.Minute)) {
						t.Fatalf("after late success: admitted=%v until %v", admitted, end)
					}
				}
			})
		}
	}
}

func TestRDRefusalWithoutHash(t *testing.T) {
	p := &accountPacer{kind: "realdebrid"}
	if marked, started, until, err := p.noteRDAddDecline(t.Context(), time.Now(), "", admission{}); err != nil || marked || started || !until.IsZero() || !reflect.DeepEqual(p.rdAdds, rdAddState{}) {
		t.Fatalf("hashless refusal: %+v err %v", p.rdAdds, err)
	}
}

func TestRDRefusalRepeatedTry(t *testing.T) {
	p := &accountPacer{kind: "realdebrid"}
	start := time.Now()
	raw, _ := hex.DecodeString(hashN(2))
	for i, h := range []string{hashN(1), base32.StdEncoding.EncodeToString(raw), hashN(3), hashN(2)} {
		at := start.Add([]time.Duration{0, 2, 7, 22}[i] * time.Minute)
		marked, started, _, err := p.noteRDAddDecline(t.Context(), at, h, admission{})
		if started != (i != 3) {
			t.Fatalf("step %d started=%v", i, started)
		}
		if err != nil || marked != (i == 0 || i == 3) {
			t.Fatalf("step %d marked %v err %v", i, marked, err)
		}
	}
	if p.answer(t.Context(), answerKey{hash: hashN(2)}, start.Add(22*time.Minute)).verdict != answerBlockedHash {
		t.Fatal("missing repeat verdict")
	}
}

func TestRDWaitingThrottle(t *testing.T) {
	p := &accountPacer{kind: "realdebrid"}
	end := time.Now().Add(2 * time.Minute)
	err := p.rdAddWaiting(end)
	var throttle *core.DebridThrottleError
	if !errors.As(err, &throttle) || throttle.Provider != "Real-Debrid" || !throttle.Until.Equal(end) || !core.SourceRetryAt(err).Equal(end) {
		t.Fatalf("throttle: %+v, want deadline %v", throttle, end)
	}
}

func TestRDRepeatedTryPreservesMarkGrowth(t *testing.T) {
	p := &accountPacer{kind: "realdebrid"}
	start := time.Now()
	for i, n := range []int{2, 1, 2, 2} {
		at := start.Add([]time.Duration{0, 720, 722, 727}[i] * time.Minute)
		if _, _, _, err := p.noteRDAddDecline(t.Context(), at, hashN(n), admission{}); err != nil {
			t.Fatal(err)
		}
	}
	at := start.Add(727 * time.Minute)
	if got := p.answer(t.Context(), answerKey{hash: hashN(2)}, at); !got.expires.Equal(at.Add(24 * time.Hour)) {
		t.Fatalf("repeat mark lasts %v", got.expires.Sub(at))
	}
}

func TestRDExpiredRetryCannotSkipWait(t *testing.T) {
	for _, reset := range []string{"quiet", "success"} {
		t.Run(reset, func(t *testing.T) {
			p := &accountPacer{kind: "realdebrid"}
			start := time.Now()
			refuse := func(minute, n int) (bool, bool, time.Time) {
				marked, started, until, err := p.noteRDAddDecline(t.Context(), start.Add(time.Duration(minute)*time.Minute), hashN(n), admission{})
				if err != nil {
					t.Fatal(err)
				}
				return marked, started, until
			}
			refuse(0, 1)
			_, _, until := refuse(2, 2)
			next := 122
			if reset == "success" {
				if err := p.noteRDAddSuccess(t.Context(), until); err != nil {
					t.Fatal(err)
				}
				next = 8
			}
			refuse(next, 3)
			marked, started, end := refuse(next+2, 2)
			if marked || !started || !end.Equal(start.Add(time.Duration(next+7)*time.Minute)) {
				t.Fatalf("retry from old ladder: marked=%v started=%v until +%v", marked, started, end.Sub(start))
			}
		})
	}
}

func TestRDWaitClockSkew(t *testing.T) {
	for _, node := range []bool{false, true} {
		t.Run(fmt.Sprintf("secondNode=%v", node), func(t *testing.T) {
			writer := &accountPacer{kind: "realdebrid"}
			reader := writer
			if node {
				db := store.OpenTest(t)
				writer = (&accountPaces{answers: &answerStore{db: db}}).forAccount("realdebrid", testKey, nil)
				reader = (&accountPaces{answers: &answerStore{db: db}}).forAccount("realdebrid", testKey, nil)
			}
			c := newRDTestClock(reader)
			start := c.now()
			for i, at := range []time.Time{start.Add(time.Hour), start.Add(time.Hour + 2*time.Minute)} {
				if _, started, _, err := writer.noteRDAddDecline(t.Context(), at, hashN(i+1), admission{}); err != nil || !started {
					t.Fatalf("refusal %d: started=%v err=%v", i, started, err)
				}
			}
			for _, delta := range []time.Duration{0, 14 * time.Minute} {
				c.set(start.Add(delta))
				if admitted, end := rdWaitOutcome(t, reader, playAdd); admitted || !end.Equal(start.Add(15*time.Minute)) {
					t.Errorf("at +%v: admitted=%v deadline +%v", delta, admitted, end.Sub(start))
				}
			}
			c.set(start.Add(15 * time.Minute))
			if admitted, _ := rdWaitOutcome(t, reader, playAdd); !admitted {
				t.Fatal("stranded beyond longest wait")
			}
		})
	}
}

func TestRDFutureAdmissions(t *testing.T) {
	now := time.Now()
	state := rdAddState{Admissions: []time.Time{now.Add(time.Hour)}}
	if next := state.reserve(now, 20*time.Second, false); !next.IsZero() {
		t.Fatalf("skewed admission held next add for %v", next.Sub(now))
	}
}

func TestRDBackgroundLanes(t *testing.T) {
	for _, l := range []lane.Lane{lane.Background, lane.BackgroundKept, lane.Prepare} {
		if !rdBackgroundLane(l) {
			t.Errorf("%v can escalate", l)
		}
	}
	for _, l := range []lane.Lane{lane.Play, lane.Ask} {
		if rdBackgroundLane(l) {
			t.Errorf("%v cannot escalate", l)
		}
	}
}

func TestRDWaitSmallRollback(t *testing.T) {
	p := &accountPacer{kind: "realdebrid"}
	clock := newRDTestClock(p)
	start := clock.now()
	for i := range 2 {
		clock.set(start.Add(time.Duration(i) * 2 * time.Minute))
		if _, started, _, err := p.noteRDAddDecline(t.Context(), clock.now(), hashN(i+1), admission{}); err != nil || !started {
			t.Fatal("expected wait", err)
		}
	}
	clock.set(start.Add(time.Minute))
	if admitted, end := rdWaitOutcome(t, p, playAdd); admitted || !end.Equal(start.Add(7*time.Minute)) {
		t.Fatalf("admitted=%v until +%v", admitted, end.Sub(start))
	}
}
