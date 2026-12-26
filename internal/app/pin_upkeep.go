package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// Preferred pins upkeep (config.Availability.PinUpkeep, off by default)
// checks once a day whether the debrid accounts still hold each preferred
// pin's torrent, and stores ready, missing or unknown for the Pinned page.
// It runs on the leader while no playback is admitted on any node, reads
// only account torrent lists (debrid.Service.HeldTorrents) and publishes a
// pass only when it completed under the settings and leadership it started
// with: playback starting, the switch turned off, any settings change or a
// change of leader cancels its read and discards it. Each started pass
// counts as the day's, recorded in the shared database before its first
// request. It never adds a torrent, reads torrent info, blocklists, changes
// a pin or its status, or sends a pin or upkeep event.
//
// It has no standing timer. It looks when it starts leading, when a setting
// or a preferred pin changes, and at the stored deadline of the next pass
// (a day after the last one started on any node). While a pass is due and
// playback holds it back it looks again after pinUpkeepRetry, or sooner
// when playback on this node stops: playback on other nodes ends by
// expiry, which no event reports. A stored record it cannot read, or a
// claim it cannot write, is tried again after one, two, four, eight and
// sixteen minutes; after that it waits for the next wake. Switched off,
// with nothing to check, or not due, it arms nothing.

const (
	pinUpkeepEvery    = 24 * time.Hour   // at most one started pass per day
	pinUpkeepRetry    = 10 * time.Minute // a due pass held back by playback
	pinUpkeepWatch    = 2 * time.Second  // how often a running read looks for playback
	pinUpkeepRecover  = time.Minute      // the first retry after a failed look, doubling
	pinUpkeepRecovers = 5                // retries after a failed look before it waits for a wake
)

// errPinUpkeepStopped is a pass that playback, a settings change or a change
// of leader ended before it could publish.
var errPinUpkeepStopped = errors.New("preferred pin upkeep stopped")

type pinUpkeep struct {
	now       func() time.Time
	enabled   func() bool
	busy      func(context.Context) (bool, error) // playback admitted on any node
	revision  func() uint64                       // the settings generation
	epoch     func() int64                        // this node's leadership epoch; 0 when not leading
	pins      func() []resolver.Pin
	last      func(context.Context) (time.Time, error)
	attempted func(context.Context) (time.Time, error)       // the shared record of the last started pass
	claim     func(context.Context, time.Time) (bool, error) // records a started pass, at most one a day
	held      func(context.Context, []string) (map[string]string, error)
	save      func(context.Context, time.Time, map[string]resolver.PinUpkeep, func() error) error
	watch     time.Duration // how often a running read looks for playback
	// arm starts the one timer the schedule sleeps on; asleep is called
	// as it blocks, with that timer's wait or zero for none.
	arm    func(time.Duration) (<-chan time.Time, func() bool)
	asleep func(time.Duration)
	// held back is set while a due pass waits for playback to end.
	heldBack *atomic.Bool
}

// pinUpkeepWake is a coalescing wake: next returns a channel closed by the
// first poke after it was taken. Its zero value is ready to use.
type pinUpkeepWake struct {
	mu sync.Mutex
	ch chan struct{}
}

func (w *pinUpkeepWake) next() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ch == nil {
		w.ch = make(chan struct{})
	}
	return w.ch
}

func (w *pinUpkeepWake) poke() {
	w.mu.Lock()
	if w.ch != nil {
		close(w.ch)
		w.ch = nil
	}
	w.mu.Unlock()
}

// runPinUpkeep runs the schedule while this node leads.
func (a *App) runPinUpkeep(ctx context.Context) {
	if a.debrid == nil || a.resolver == nil || a.playback == nil {
		return
	}
	var heldBack atomic.Bool
	defer a.playback.Subscribe(wakeWhenPlaybackEnds(&heldBack, &a.pinUpkeepWake))()
	u := pinUpkeep{
		now:       time.Now,
		enabled:   func() bool { return a.cfg.Get().Availability.PinUpkeep },
		busy:      func(ctx context.Context) (bool, error) { return playbackBusy(ctx, a.playback) },
		revision:  a.cfg.Generation,
		epoch:     a.cluster.Epoch,
		pins:      a.resolver.Pins,
		last:      a.resolver.LastPinUpkeep,
		attempted: a.resolver.PinUpkeepAttempted,
		claim: func(ctx context.Context, at time.Time) (bool, error) {
			return a.resolver.ClaimPinUpkeep(ctx, at, pinUpkeepEvery)
		},
		held:     a.debrid.HeldTorrents,
		save:     a.resolver.SavePinUpkeep,
		watch:    pinUpkeepWatch,
		heldBack: &heldBack,
	}
	u.run(ctx, &a.pinUpkeepWake, func(err error) { a.log.Debug("preferred pin upkeep not saved", "err", err) })
}

// wakeWhenPlaybackEnds wakes a pass held back by playback when a stream
// on this node ends. It only pokes, and only while a pass waits for it.
func wakeWhenPlaybackEnds(heldBack *atomic.Bool, wake *pinUpkeepWake) func(playback.Event) {
	return func(ev playback.Event) {
		if (ev.Kind == "stop" || ev.Kind == "error") && heldBack.Load() {
			wake.poke()
		}
	}
}

// run looks whenever it is woken or its one deadline passes, until ctx ends.
// A look that failed with no deadline to keep is retried a bounded number
// of times; each wake starts a fresh count.
func (u pinUpkeep) run(ctx context.Context, wake *pinUpkeepWake, failed func(error)) {
	failures := 0
	for ctx.Err() == nil {
		woken := wake.next()
		wait, err := u.next(ctx)
		if err != nil && ctx.Err() == nil {
			failed(err)
		}
		switch {
		case err == nil || wait > 0:
			failures = 0
		case failures < pinUpkeepRecovers:
			wait = pinUpkeepRecover << failures
			failures++
		}
		var fired <-chan time.Time
		stop := func() bool { return false }
		if wait > 0 {
			fired, stop = u.timer(wait)
		}
		if u.asleep != nil {
			u.asleep(wait)
		}
		select {
		case <-ctx.Done():
		case <-woken:
			failures = 0
		case <-fired:
		}
		stop()
	}
}

func (u pinUpkeep) timer(d time.Duration) (<-chan time.Time, func() bool) {
	if u.arm != nil {
		return u.arm(d)
	}
	t := time.NewTimer(d)
	return t.C, t.Stop
}

// next runs the pass when it is due and returns how long until it should
// look again. Zero with no error arms no timer; zero with an error is a
// failed look, which run retries.
//
// A stream ending on this node wakes the schedule only while it is held
// back. That interest is set before the pass looks for playback, so a stream
// that ends while it decides still wakes it, and cleared once it knows the
// pass was not held back.
func (u pinUpkeep) next(ctx context.Context) (time.Duration, error) {
	u.setHeldBack(true)
	wait, held, err := u.look(ctx)
	u.setHeldBack(held)
	return wait, err
}

func (u pinUpkeep) look(ctx context.Context) (wait time.Duration, held bool, err error) {
	if !u.enabled() || u.epoch() == 0 {
		return 0, false, nil
	}
	if len(upkeepHashes(u.pins())) == 0 {
		// Nothing to check: only results stored by earlier passes are due,
		// for clearing.
		if last, err := u.last(ctx); err != nil || last.IsZero() {
			return 0, false, err
		}
		err := u.pass(ctx)
		if last, lastErr := u.last(ctx); lastErr != nil || !last.IsZero() {
			return heldBackOr(err, lastErr)
		}
		return 0, false, err
	}
	at, err := u.attempted(ctx)
	if err != nil {
		return 0, false, err
	}
	if wait := u.until(at); wait > 0 {
		return wait, false, nil
	}
	err = u.pass(ctx)
	at, atErr := u.attempted(ctx)
	if atErr != nil {
		return 0, false, errors.Join(err, atErr)
	}
	if wait := u.until(at); wait > 0 {
		// Claimed here or on another node: the day's pass has started.
		return wait, false, err
	}
	return heldBackOr(err, nil)
}

// until is how long until the pass after one started at is due.
func (u pinUpkeep) until(at time.Time) time.Duration {
	if at.IsZero() {
		return 0
	}
	return at.Add(pinUpkeepEvery).Sub(u.now())
}

// heldBackOr is the outcome of a due pass that did not start or finish:
// held back when playback stopped it or kept it from starting, otherwise a
// failed look.
func heldBackOr(err, readErr error) (time.Duration, bool, error) {
	if readErr == nil && (err == nil || errors.Is(err, errPinUpkeepStopped)) {
		return pinUpkeepRetry, true, err
	}
	return 0, false, errors.Join(err, readErr)
}

func (u pinUpkeep) setHeldBack(v bool) {
	if u.heldBack != nil {
		u.heldBack.Store(v)
	}
}

// upkeepHashes lists each preferred torrent pin's hash once.
func upkeepHashes(pins []resolver.Pin) []string {
	var hashes []string
	seen := map[string]bool{}
	for _, p := range pins {
		if h := resolver.UpkeepHash(p); h != "" && !seen[h] {
			seen[h] = true
			hashes = append(hashes, h)
		}
	}
	return hashes
}

// playbackAdmission is the part of the playback manager the pass reads.
type playbackAdmission interface {
	Admitted(context.Context) (bool, error)
}

// playbackBusy reports playback admitted on this node or another one, live
// TV channels included. Other nodes' admissions that cannot be read are an
// error while the lookup is still needed, never playback: a failed look.
// Before the day's pass is claimed it gets the bounded retries; a read
// already under way stops on it, and the claimed pass counts as the day's,
// as with any other failure after the claim.
func playbackBusy(ctx context.Context, m playbackAdmission) (bool, error) {
	on, err := m.Admitted(ctx)
	if err != nil && !on && ctx.Err() == nil {
		return false, fmt.Errorf("playback admissions: %w", err)
	}
	return on, nil
}

// pass runs one upkeep pass when it is on, due and nothing plays.
func (u pinUpkeep) pass(ctx context.Context) error {
	if !u.enabled() {
		return nil
	}
	if on, err := u.busy(ctx); on || err != nil {
		return err
	}
	rev, epoch := u.revision(), u.epoch()
	if epoch == 0 {
		return nil
	}
	// current fails once anything the pass started with has changed, or
	// once the read was stopped, with the reason it was stopped; still also
	// fails while something plays (errPinUpkeepStopped) or when playback
	// admissions cannot be read (that error: a failed look, never playback).
	// Both run before every list request and before the save; current runs
	// again inside the save.
	var stopped atomic.Pointer[error]
	current := func() error {
		if why := stopped.Load(); why != nil {
			return *why
		}
		if ctx.Err() != nil || !u.enabled() || u.revision() != rev || u.epoch() != epoch {
			return errPinUpkeepStopped
		}
		return nil
	}
	still := func(ctx context.Context) error {
		if err := current(); err != nil {
			return err
		}
		on, err := u.busy(ctx)
		if err != nil {
			return err
		}
		if on {
			return errPinUpkeepStopped
		}
		return nil
	}
	hashes := upkeepHashes(u.pins())
	if len(hashes) == 0 {
		last, err := u.last(ctx)
		if err != nil || last.IsZero() {
			return err
		}
		// No preferred torrent pins left: clear what earlier passes stored.
		return u.store(ctx, nil, still, current)
	}
	// The pass counts as the day's from here on, whatever ends it.
	if ok, err := u.claim(ctx, u.now()); err != nil || !ok {
		return err
	}
	// The read in flight is cancelled once still fails, polled every
	// u.watch: playback admitted, the switch or another setting changed, or
	// leadership lost. It is cancelled with that reason as its cause. The
	// pass is then discarded even if its read finished and playback ended
	// before the save.
	readCtx, cancel := context.WithCancelCause(ctx)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		t := time.NewTicker(u.watch)
		defer t.Stop()
		for {
			select {
			case <-readCtx.Done():
				return
			case <-t.C:
				if err := still(readCtx); err != nil {
					stopped.Store(&err)
					cancel(err)
					return
				}
			}
		}
	}()
	stopWatch := func() {
		cancel(nil)
		<-watched
	}
	defer stopWatch()
	// Each account list page is a background call, and the pass stops
	// before any request once still fails.
	listCtx := core.WithBackgroundBudget(readCtx, func(ctx context.Context, _, _ string, n int64) error {
		if n > 0 {
			if err := still(ctx); err != nil {
				return errors.Join(context.Canceled, err)
			}
		}
		return nil
	})
	held, err := u.held(listCtx, hashes)
	stopWatch() // everything the watcher saw now counts in current
	if err != nil {
		// A read the watcher stopped says why.
		if why := current(); why != nil {
			return errors.Join(why, err)
		}
		return err
	}
	out := make(map[string]resolver.PinUpkeep, len(held))
	for h, s := range held {
		out[h] = resolver.PinUpkeep(s)
	}
	return u.store(ctx, out, still, current)
}

// store saves a completed pass if nothing changed since it started.
func (u pinUpkeep) store(ctx context.Context, held map[string]resolver.PinUpkeep, still func(context.Context) error, current func() error) error {
	if err := still(ctx); err != nil {
		return err
	}
	return u.save(ctx, u.now(), held, current)
}
