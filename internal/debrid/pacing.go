package debrid

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/lru"
)

const (
	maxAccountPause       = maxBackoff
	blockedHashTTL        = 7 * 24 * time.Hour
	defaultRDAddSpacing   = 20 * time.Second
	rdCachedAddSpacing    = 2500 * time.Millisecond
	rdAddsPerMinute       = 12
	rdHintedAddsPerMinute = 24
	// rdAddDeclineRecentWindow ends a Real-Debrid add wait ladder that saw
	// no refusal for this long: the next refusal starts again at the first
	// wait.
	rdAddDeclineRecentWindow = 2 * time.Hour
	// rdAddMarkNewDay is how long after the refusal that set a release's
	// mark another refusal of it counts as a later day and lengthens it.
	rdAddMarkNewDay = 12 * time.Hour
	// rdAddMarkMemory is how long a release's refusal history is kept
	// after the refusal that last set its mark: the longest mark plus a day.
	rdAddMarkMemory = blockedHashTTL + 24*time.Hour
	// rdAddMarkRecords bounds the per-account refusal history.
	rdAddMarkRecords = 256
)

// defaultRDAddHoldSteps are the waits after a Real-Debrid add refusal: the
// first after a refusal with the account open, the next ones after each
// refused first try once a wait ended. The last one repeats.
var defaultRDAddHoldSteps = [...]time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute}

// rdAddMarkTTLs are how long a release whose refusal started a wait is not
// asked again: a few hours, then a day and a week when it is refused again
// on later days.
var rdAddMarkTTLs = [...]time.Duration{6 * time.Hour, 24 * time.Hour, blockedHashTTL}

type accountPaces struct {
	mu               sync.Mutex
	accounts         map[[32]byte]*accountPacer
	onPause          func(*accountPacer, time.Time, bool)
	onAddPause       func()
	onRecovered      func(*accountPacer, time.Time)
	onThrottleImpact func(context.Context, *accountPacer, time.Time)
	share            func(int) int
	answers          *answerStore
}

func (r *accountPaces) forAccount(kind, key string, now func() time.Time) *accountPacer {
	id := sha256.Sum256([]byte(kind + "\x00" + key))
	identity := hex.EncodeToString(id[:])
	if now == nil {
		now = time.Now
	}
	if r == nil {
		return &accountPacer{identity: identity, kind: kind, now: now}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.accounts == nil {
		r.accounts = make(map[[32]byte]*accountPacer)
	}
	if r.accounts[id] == nil {
		r.accounts[id] = &accountPacer{identity: identity, kind: kind, now: now, answers: r.answers, onPause: r.onPause, onAddPause: r.onAddPause, onRecovered: r.onRecovered, onThrottleImpact: r.onThrottleImpact, share: r.share}
	}
	return r.accounts[id]
}

type accountPacer struct {
	reads                                           keepReadWindow
	mu                                              sync.Mutex
	adds, other                                     []time.Time
	waiting, spacingWaiters, foreground, background int
	until, lastLimited                              time.Time
	reportedRecovery                                time.Time
	rdAdds                                          rdAddState
	rdAdmissionMu                                   sync.Mutex
	rdPendingAdmissions                             []rdPendingAdd
	hintedAddSpacing                                time.Duration
	addSpacing                                      time.Duration
	addHoldSteps                                    []time.Duration
	strikes                                         int
	generation                                      uint64
	identity, kind                                  string
	label                                           atomic.Pointer[string]
	now                                             func() time.Time
	rdNow                                           func() time.Time                           // Real-Debrid add waits and marks; tests set it
	wait                                            func(context.Context, time.Duration) error // the wait for a slot (slotWait); tests set it
	answers                                         *answerStore
	learned                                         *lru.Cache[answerKey, learnedAnswer]
	acquiring                                       map[string]*hashOwner
	keepSends                                       map[string]time.Time
	api                                             APICallStats
	onPause                                         func(*accountPacer, time.Time, bool)
	onAddPause                                      func()
	onRecovered                                     func(*accountPacer, time.Time)
	onThrottleImpact                                func(context.Context, *accountPacer, time.Time)
	share                                           func(int) int
}

type pacedProvider interface {
	accountPace() *accountPacer
}

func lowPriority(ctx context.Context) bool {
	if core.KeepPlay(ctx) {
		return false
	}
	previous, _ := core.NextEpisodePreparation(ctx)
	return previous != 0 || core.IsSpeculative(ctx) || core.SpeculativeIndexerWork(ctx) || core.IsBackgroundCheck(ctx) || isAnalysisRead(ctx) || core.KeptBackground(ctx)
}

// yieldsToPlay is lowPriority, or a keep add without explicit Play: an owner's
// Keep press may add, but it queues behind anyone playing on the account
// rather than beside them. A refusal for it is a wait (ErrBudgetExhausted),
// never a reason to skip the release.
func yieldsToPlay(ctx context.Context) bool {
	return lowPriority(ctx) || core.KeepAdd(ctx) && !core.ExplicitPlay(ctx)
}

// inheritedAddPermissionKey holds the context of the request that opened a
// detached reader's source: its add permission and lane are read from it
// live, so a warm-up a Play promotes gains both.
type inheritedAddPermissionKey struct{}

// trialAdd reports add permission and the next-episode session check:
// live is that check's answer and asked whether it was made, here or for
// the request a detached reader inherited its permission from. The check
// runs at most once.
func trialAdd(ctx context.Context) (allowed, live, asked bool) {
	if src, ok := ctx.Value(inheritedAddPermissionKey{}).(context.Context); ok {
		if allowed, live, asked = trialAdd(src); !allowed {
			return false, live, asked
		}
	}
	if !lowPriority(ctx) {
		return true, live, asked
	}
	_, playing := core.NextEpisodePreparation(ctx)
	if playing == nil || core.KeptBackground(ctx) || core.IsBackgroundCheck(ctx) || isAnalysisRead(ctx) {
		return false, live, asked
	}
	live = playing()
	return live, live, true
}

// slotWait waits d for a slot to free: sleep, or the wait a test injects.
func (p *accountPacer) slotWait(ctx context.Context, d time.Duration) error {
	if p.wait != nil {
		return p.wait(ctx, d)
	}
	return sleep(ctx, d)
}

func (p *accountPacer) clock() time.Time {
	if p.now == nil {
		return time.Now()
	}
	return p.now()
}

// Capture the account generations and priority at admission. A response can
// arrive after another request started a wait or a warm-up became a Play.
type admission struct {
	keepAt time.Time
	// windowAt is when the request took its place in the minute window
	// (window); zero when it took none. windowAdd: the add window.
	windowAt   time.Time
	windowAdd  bool
	generation uint64
	waitUntil  time.Time
	duringWait bool
	background bool
}

func rdBackgroundLane(l lane.Lane) bool {
	return l == lane.Background || l == lane.BackgroundKept || l == lane.Prepare
}

func (p *accountPacer) reserve(ctx context.Context, add bool) (admission, func(), error) {
	var slot admission
	// The lane is read before p.mu is taken and before yieldsToPlay, and the
	// shadow reports after p.mu is released: a Play promoting a warm-up while
	// this call waits for the lock shows as a difference without the
	// promoted mark.
	read, background := laneOf(ctx), false
	defer func() { shadowWait(lane.SiteReserve, read, kindClass(p.kind), background) }()
	p.mu.Lock()
	background = yieldsToPlay(ctx)
	slot.background = background || rdBackgroundLane(read.Lane)
	if background {
		defer p.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return admission{}, nil, err
		}
		now := p.clock()
		waiting := p.waiting
		if !add {
			waiting -= p.spacingWaiters
		}
		if now.Before(p.until) {
			return admission{}, nil, fmt.Errorf("%w: %w", p.throttleErrorAt(p.until), core.ErrBudgetExhausted)
		}
		if waiting > 0 || p.foreground > 0 || p.background > 0 {
			if core.KeepWork(ctx) {
				return admission{}, nil, core.ErrWaitingForSlot
			}
			return admission{}, nil, core.ErrBudgetExhausted
		}
		p.background++
		next, err := p.reserveSlot(ctx, p.clock(), add, true, &slot)
		p.background--
		if err != nil {
			return admission{}, nil, err
		}
		waiting = p.waiting
		if !add {
			waiting -= p.spacingWaiters
		}
		switch {
		case ctx.Err() != nil:
			err = ctx.Err()
		case !next.IsZero() && core.KeepWork(ctx):
			err = &core.SourceCooldownError{Account: p.kind, Until: next, Cause: core.ErrWaitingForSlot}
		case core.KeepWork(ctx) && (waiting > 0 || p.foreground > 0):
			err = core.ErrWaitingForSlot
		case !next.IsZero() || waiting > 0 || p.foreground > 0 || p.clock().Before(p.until):
			err = core.ErrBudgetExhausted
		}
		if err != nil {
			if !slot.keepAt.IsZero() {
				p.mu.Unlock()
				refundErr := p.refundKeepAdmission(ctx, slot.keepAt)
				p.mu.Lock()
				if refundErr != nil {
					return admission{}, nil, refundErr
				}
			}
			return admission{}, nil, err
		}
		p.background++
		slot.generation = p.generation
		return slot, func() {
			p.mu.Lock()
			p.background--
			p.mu.Unlock()
		}, nil
	}
	p.waiting++
	defer func() {
		p.waiting--
		p.mu.Unlock()
	}()
	for {
		if err := ctx.Err(); err != nil {
			return admission{}, nil, err
		}
		now := p.clock()
		if now.Before(p.until) {
			return admission{}, nil, p.throttleErrorAt(p.until)
		}
		var deferred error
		if add && p.pacesRDAdds() {
			deferred = core.ErrDebridAddPaced
		}
		next, err := p.reserveSlot(ctx, p.clock(), add, false, &slot)
		if err != nil {
			return admission{}, nil, err
		}
		if err := ctx.Err(); err != nil {
			return admission{}, nil, err
		}
		if p.clock().Before(p.until) {
			continue
		}
		if next.IsZero() {
			p.foreground++
			slot.generation = p.generation
			return slot, func() {
				p.mu.Lock()
				p.foreground--
				p.mu.Unlock()
			}, nil
		}
		if deferred == nil {
			deferred = p.throttleErrorAt(time.Time{})
		}
		if deadline, ok := core.DebridPlaybackDeadline(ctx); ok && !next.Before(deadline) {
			return admission{}, nil, deferred
		}
		spacingWait := deferred == core.ErrDebridAddPaced
		if spacingWait {
			p.spacingWaiters++
		}
		p.mu.Unlock()
		err = p.slotWait(ctx, next.Sub(p.clock()))
		p.mu.Lock()
		if spacingWait {
			p.spacingWaiters--
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return admission{}, nil, deferred
		}
		if err != nil {
			return admission{}, nil, err
		}
	}
}

// windowAt reserves a request or returns the earliest free slot, recording
// the place taken in slot. The default budget is 132/min against Real-Debrid's
// documented 250/min. Background calls can use at most a third of either
// budget, leaving the rest for Play.
func (p *accountPacer) windowAt(now time.Time, add, background bool, slot *admission) time.Time {
	times, limit := &p.other, 120
	if add {
		times, limit = &p.adds, 12
	} else if p.kind == config.DebridEasyDebrid || p.kind == config.DebridDebrider {
		limit = 60 // conservative Ether limit until the upstream budget is known
	}
	if p.share != nil {
		limit = p.share(limit)
	}
	next := reserveMinuteWindow(times, now, limit, background)
	if next.IsZero() && slot != nil {
		slot.windowAt, slot.windowAdd = now, add
	}
	return next
}

// unwindow gives back the window place slot took.
func (p *accountPacer) unwindow(slot admission) {
	if slot.windowAt.IsZero() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	times := &p.other
	if slot.windowAdd {
		times = &p.adds
	}
	for i := len(*times) - 1; i >= 0; i-- {
		if (*times)[i].Equal(slot.windowAt) {
			*times = slices.Delete(*times, i, i+1)
			return
		}
	}
}

func reserveMinuteWindow(times *[]time.Time, now time.Time, limit int, background bool) time.Time {
	if background {
		limit /= 3
		if limit == 0 {
			return now.Add(time.Minute)
		}
	}
	for len(*times) > 0 && !now.Before((*times)[0].Add(time.Minute)) {
		*times = (*times)[1:]
	}
	if n := len(*times); n >= limit {
		return (*times)[n-limit].Add(time.Minute)
	}
	*times = append(*times, now)
	return time.Time{}
}

// configureRDAdds applies the Real-Debrid add-only policy to this account.
// Tests may supply short hold steps; production uses the fixed escalation.
func (p *accountPacer) configureRDAdds(spacing time.Duration, holdSteps []time.Duration) {
	p.configureRDAddPace(spacing, 0, holdSteps)
}

func (p *accountPacer) configureRDAddPace(spacing, hinted time.Duration, holdSteps []time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hintedAddSpacing = hinted
	p.addSpacing = max(time.Duration(0), spacing)
	if holdSteps != nil {
		p.addHoldSteps = append([]time.Duration(nil), holdSteps...)
	}
}

func (p *accountPacer) throttle(generation uint64, delay time.Duration) (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.clock()
	if generation == p.generation {
		p.generation++
		// Success on a read says nothing about a throttled add endpoint.
		// Decay the escalation only after a sustained quiet period.
		if now.Sub(p.lastLimited) > 10*time.Minute {
			p.strikes = 0
		}
		p.lastLimited = now
		p.strikes = min(p.strikes+1, 5)
		if delay <= 0 {
			delay = min(2*time.Minute, 8*time.Second<<(p.strikes-1))
		}
	}
	// An older in-flight request may carry a longer explicit Retry-After.
	if next := now.Add(delay); delay > 0 && next.After(p.until) {
		started := !now.Before(p.until)
		p.until = next
		return next, started
	}
	return time.Time{}, false
}

func (p *accountPacer) applyPause(until time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if until.After(p.until) {
		p.until = until
		p.generation++
	}
}

func (p *accountPacer) retryAt() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.until
}

func (p *accountPacer) cooldown() error {
	until := p.retryAt()
	if !p.clock().Before(until) {
		return nil
	}
	return p.throttleErrorAt(until)
}

func (p *accountPacer) setLabel(label string) {
	p.label.Store(&label)
}

func (p *accountPacer) throttleErrorAt(until time.Time) error {
	if label := p.label.Load(); label != nil && *label != "" {
		return &core.DebridThrottleError{Provider: *label, Until: until}
	}
	label, _ := kindLabel(p.kind)
	if label == "" {
		label = "The debrid provider"
	}
	return &core.DebridThrottleError{Provider: label, Until: until}
}

func pacedCall[T any](ctx context.Context, p *accountPacer, r apiRequest, add bool, request func(context.Context, apiRequest) (T, error)) (T, error) {
	var zero T
	r.pace, r.paced = p, true
	if _, bounded := core.DebridPlaybackDeadline(ctx); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, providerOpTimeout)
		defer cancel()
	}
	if add && !addAllowed(ctx, lane.SitePacedAdd, kindClass(p.kind)) {
		return zero, errBackgroundUndecided
	}
	t := keepTicketOf(ctx)
	slot, release, err := p.reserve(ctx, add)
	r.slot = slot
	if err != nil {
		p.throttleImpact(ctx, err)
		return zero, err
	}
	// A Keep mutation (an add or a selection) gives back what it took when
	// it never leaves: its slot on every exit, a panic in a callback too,
	// and its place in the window.
	keepMutation := t != nil && (add || endpointClass(r) == "select")
	if t != nil {
		release = sync.OnceFunc(release)
		defer release()
	}
	var delay time.Duration
	r.retryDelay = &delay
	if r.dispatched == nil && (!slot.keepAt.IsZero() || keepMutation) {
		r.dispatched = new(bool)
	}
	began := p.clock()
	value, err := request(ctx, r)
	if r.dispatched != nil && !*r.dispatched {
		if !slot.keepAt.IsZero() {
			if refundErr := p.refundKeepAdmission(ctx, slot.keepAt); refundErr != nil {
				err = errors.Join(err, refundErr)
			}
		}
		if keepMutation {
			// A Keep mutation that never left takes no place in the window.
			p.unwindow(slot)
		}
	}
	if !errors.Is(err, ErrRateLimited) {
		release()
		if err == nil {
			p.successAfterPause(began)
		} else {
			p.throttleImpact(ctx, err)
		}
		return value, err
	}
	var httpLimit *rateLimitError
	if !errors.As(err, &httpLimit) {
		p.noteLimit(false)
	}
	until, started := p.throttle(slot.generation, delay)
	release()
	if !until.IsZero() && p.onPause != nil {
		p.onPause(p, until, started)
	}
	if core.IndexerPurpose(ctx) == core.IndexerPurposeTest {
		return value, err
	}
	cause := fmt.Errorf("%w: %w", p.throttleErrorAt(p.retryAt()), err)
	if yieldsToPlay(ctx) {
		cause = fmt.Errorf("%w: %w", cause, core.ErrBudgetExhausted)
	}
	p.throttleImpact(ctx, cause)
	return zero, cause
}

func (p *accountPacer) pauseRefusal(delay time.Duration) {
	if delay <= 0 {
		delay = 30 * time.Second
	}
	p.pause(delay)
}

// pause records an account-wide upstream refusal. Only the transition into
// cooldown is reported to the owner. Extensions still reach cluster peers.
func (p *accountPacer) pause(delay time.Duration) {
	p.mu.Lock()
	now := p.clock()
	started := !now.Before(p.until)
	until := now.Add(min(delay, maxAccountPause))
	changed := until.After(p.until)
	if changed {
		p.until = until
		p.generation++
	}
	p.mu.Unlock()
	if changed && p.onPause != nil {
		p.onPause(p, until, started)
	}
}

func allAccountsCoolingDown(ctx context.Context, entries []*entry) error {
	var first error
	var firstAccount *accountPacer
	for _, e := range entries {
		if e.api == nil {
			return nil
		}
		err := e.api.cooldown()
		if err == nil {
			return nil
		}
		if first == nil || core.SourceRetryAt(err).Before(core.SourceRetryAt(first)) {
			first, firstAccount = err, e.api
		}
	}
	if firstAccount != nil {
		firstAccount.throttleImpact(ctx, first)
	}
	return first
}

func (p *accountPacer) successAfterPause(began time.Time) {
	if p.onRecovered == nil {
		return
	}
	p.mu.Lock()
	now := p.clock()
	report := !p.until.IsZero() && !began.Before(p.until) && p.until.After(p.reportedRecovery)
	if report {
		p.reportedRecovery = now
	}
	p.mu.Unlock()
	if report {
		p.onRecovered(p, now)
	}
}

func (p *accountPacer) throttleImpact(ctx context.Context, err error) {
	var throttle *core.DebridThrottleError
	if p.onThrottleImpact != nil && errors.As(err, &throttle) && !throttle.Until.IsZero() {
		p.onThrottleImpact(ctx, p, throttle.Until)
	}
}
