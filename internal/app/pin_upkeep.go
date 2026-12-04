package app

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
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

const (
	pinUpkeepEvery = 24 * time.Hour   // at most one started pass per day
	pinUpkeepTick  = 10 * time.Minute // how often the leader looks whether one is due
	pinUpkeepWatch = 2 * time.Second  // how often a running read looks for playback
)

// errPinUpkeepStopped is a pass that playback, a settings change or a change
// of leader ended before it could publish.
var errPinUpkeepStopped = errors.New("preferred pin upkeep stopped")

type pinUpkeep struct {
	now      func() time.Time
	enabled  func() bool
	busy     func(context.Context) bool // playback admitted on any node, or unknown
	revision func() uint64              // the settings generation
	epoch    func() int64               // this node's leadership epoch; 0 when not leading
	pins     func() []resolver.Pin
	last     func(context.Context) (time.Time, error)
	claim    func(context.Context, time.Time) (bool, error) // records a started pass, at most one a day
	held     func(context.Context, []string) (map[string]string, error)
	save     func(context.Context, time.Time, map[string]resolver.PinUpkeep, func() error) error
	watch    time.Duration // how often a running read looks for playback
}

// runPinUpkeep runs the pass while this node leads.
func (a *App) runPinUpkeep(ctx context.Context) {
	if a.debrid == nil || a.resolver == nil || a.playback == nil {
		return
	}
	u := pinUpkeep{
		now:      time.Now,
		enabled:  func() bool { return a.cfg.Get().Availability.PinUpkeep },
		busy:     func(ctx context.Context) bool { return playbackBusy(ctx, a.playback) },
		revision: a.cfg.Generation,
		epoch:    a.cluster.Epoch,
		pins:     a.resolver.Pins,
		last:     a.resolver.LastPinUpkeep,
		claim: func(ctx context.Context, at time.Time) (bool, error) {
			return a.resolver.ClaimPinUpkeep(ctx, at, pinUpkeepEvery)
		},
		held:  a.debrid.HeldTorrents,
		save:  a.resolver.SavePinUpkeep,
		watch: pinUpkeepWatch,
	}
	t := time.NewTicker(pinUpkeepTick)
	defer t.Stop()
	for {
		if err := u.pass(ctx); err != nil && ctx.Err() == nil {
			a.log.Debug("preferred pin upkeep not saved", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// playbackAdmission is the part of the playback manager the pass reads.
type playbackAdmission interface {
	Admitted(context.Context) (bool, error)
}

// playbackBusy reports playback admitted on this node or another one, live
// TV channels included. Other nodes' admissions that cannot be read count as
// playback while the lookup is still needed.
func playbackBusy(ctx context.Context, m playbackAdmission) bool {
	on, err := m.Admitted(ctx)
	return on || (err != nil && ctx.Err() == nil)
}

// pass runs one upkeep pass when it is on, due and nothing plays.
func (u pinUpkeep) pass(ctx context.Context) error {
	if !u.enabled() || u.busy(ctx) {
		return nil
	}
	rev, epoch := u.revision(), u.epoch()
	if epoch == 0 {
		return nil
	}
	// current fails once anything the pass started with has changed, or
	// once the read was stopped; still also fails while something plays.
	// Both run before every list request and before the save; current runs
	// again inside the save.
	var stopped atomic.Bool
	current := func() error {
		if stopped.Load() || ctx.Err() != nil || !u.enabled() || u.revision() != rev || u.epoch() != epoch {
			return errPinUpkeepStopped
		}
		return nil
	}
	still := func(ctx context.Context) error {
		if err := current(); err != nil {
			return err
		}
		if u.busy(ctx) {
			return errPinUpkeepStopped
		}
		return nil
	}
	var hashes []string
	seen := map[string]bool{}
	for _, p := range u.pins() {
		if h := resolver.UpkeepHash(p); h != "" && !seen[h] {
			seen[h] = true
			hashes = append(hashes, h)
		}
	}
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
	// leadership lost. The pass is then discarded even if its read finished
	// and playback ended before the save.
	readCtx, cancel := context.WithCancel(ctx)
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
				if still(readCtx) != nil {
					stopped.Store(true)
					cancel()
					return
				}
			}
		}
	}()
	stopWatch := func() {
		cancel()
		<-watched
	}
	defer stopWatch()
	// Each account list page is a background call, and the pass stops
	// before any request once still fails.
	listCtx := core.WithBackgroundBudget(readCtx, func(ctx context.Context, _, _ string, n int64) error {
		if n > 0 && still(ctx) != nil {
			return errors.Join(context.Canceled, errPinUpkeepStopped)
		}
		return nil
	})
	held, err := u.held(listCtx, hashes)
	stopWatch() // everything the watcher saw now counts in current
	if err != nil {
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
