package newznab

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

const (
	// maxBackgroundPaceWait bounds how long a background request may wait in
	// the pacer. A background caller whose turn would come later is refused
	// at once with core.ErrIndexerHostBusy, and one pushed back past the
	// bound by higher-priority work gives up with the same error. Neither
	// reaches the breaker.
	maxBackgroundPaceWait = 8 * time.Second

	// minPaceDeadlineHeadroom is the least time a background request must
	// still have before ctx's deadline when its turn comes.
	minPaceDeadlineHeadroom = 5 * time.Second
)

// PacedBusyError refuses a request for which the indexer's
// request pacing has no free turn within the wait bound. It wraps
// core.ErrIndexerHostBusy, and RetryAfter says when a turn is likely free,
// so a caller can defer retrying.
type PacedBusyError struct {
	RetryAfter time.Duration
}

func (e *PacedBusyError) Error() string {
	return core.ErrIndexerHostBusy.Error() + " (request pacing)"
}

func (e *PacedBusyError) Unwrap() error { return core.ErrIndexerHostBusy }

// PacedRetryAfter reports the retry hint of a request pacing refusal.
func PacedRetryAfter(err error) (time.Duration, bool) {
	var pe *PacedBusyError
	if errors.As(err, &pe) {
		return pe.RetryAfter, true
	}
	return 0, false
}

// paceClass orders waiters: a lower class is always sent first.
type paceClass int

const (
	// paceForeground is interactive and playback work. It queues ahead of
	// background work and may wait up to the existing request deadline.
	paceForeground paceClass = iota
	// paceGrab is a background NZB or torrent download. It goes ahead of
	// background searches: a download is what feeds validation, and a
	// search whose candidates can never be fetched is wasted.
	paceGrab
	// paceSearch is every other background request.
	paceSearch
	paceClasses
)

type paceWaiter struct {
	preview bool
	class   paceClass
	ready   chan struct{}
	granted bool // under pacer.mu
}

// pacer schedules departures by priority, with FIFO ordering in each class.
type pacer struct {
	mu      sync.Mutex
	queue   [paceClasses][]*paceWaiter
	timer   *time.Timer
	timerID uint64

	createdAt       time.Time
	last, learnedAt time.Time
	spacing         time.Duration
	interval        time.Duration
	hint            time.Duration
	hintUntil       time.Time

	daily, quota backgroundQuota
}

const paceQuietPeriod = 30 * time.Minute

func (p *pacer) hasWaitersLocked() bool {
	for _, q := range p.queue {
		if len(q) > 0 {
			return true
		}
	}
	return false
}

func (p *pacer) hasWaiters() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hasWaitersLocked()
}

// unpaced reports whether p has no queued waiters and no active learned,
// header, daily or quota pacing state, returning its last activity time for
// idle eviction.
func (p *pacer) unpaced(now time.Time) (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hasWaitersLocked() {
		return time.Time{}, false
	}
	if p.shortInterval(now) > 0 {
		return time.Time{}, false
	}
	if p.daily.interval > 0 {
		return time.Time{}, false
	}
	if p.quota.interval > 0 && now.Before(p.quota.until) {
		return time.Time{}, false
	}
	ref := p.last
	if ref.IsZero() {
		ref = p.createdAt
	}
	return ref, true
}

func (p *pacer) shortInterval(now time.Time) time.Duration {
	// Probe gently after each quiet period, eventually returning to unpaced.
	for p.interval > 0 && !now.Before(p.learnedAt.Add(paceQuietPeriod)) {
		p.learnedAt = p.learnedAt.Add(paceQuietPeriod)
		p.interval = p.interval * 3 / 4
		if p.interval < 250*time.Millisecond {
			p.interval = 0
		}
	}
	if now.Before(p.hintUntil) {
		return max(p.interval, p.hint)
	}
	return p.interval
}

func (p *pacer) noteThrottle() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	p.shortInterval(now)
	// Concurrent refusals of a burst teach the pacer once. A later
	// refusal increases spacing even if the host sends no rate headers.
	if now.Sub(p.learnedAt) < time.Second {
		return
	}
	if now.Before(p.hintUntil) {
		p.interval = max(p.interval, p.hint)
	} else {
		p.interval = max(p.interval, min(time.Minute, max(time.Second, p.spacing*5/4, p.interval*3/2)))
	}
	p.learnedAt = now
	p.rearmLocked(now)
}

func (p *pacer) noteHeader(interval, validFor time.Duration) {
	if interval <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	p.hint, p.hintUntil = interval, now.Add(validFor)
	p.rearmLocked(now)
}

// backgroundQuota smooths unattended requests with room for short bursts.
type backgroundQuota struct {
	interval, burst time.Duration
	next, until     time.Time
}

func (q *backgroundQuota) set(window time.Duration, limit int, until time.Time) {
	q.interval = window / time.Duration(limit) * 20 / 19
	q.burst = q.interval * time.Duration(max(4, min(16, limit/10)))
	q.until = until
}

func (q *backgroundQuota) readyAt() time.Time {
	ready := q.next.Add(-q.burst)
	if !q.until.IsZero() && q.until.Before(ready) {
		return q.until
	}
	return ready
}

func (q *backgroundQuota) depart(now time.Time) {
	if q.interval <= 0 || (!q.until.IsZero() && !now.Before(q.until)) {
		return
	}
	// Foreground bursts can spend the reserve without building up
	// unbounded pacing debt for the background queue.
	q.next = earlier(later(q.next, now).Add(q.interval), now.Add(q.burst+q.interval))
}

func (p *pacer) noteDailyLimit(limit int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.daily.set(24*time.Hour, limit, time.Time{})
	p.rearmLocked(time.Now())
}

func (p *pacer) noteQuotaHeader(window time.Duration, limit int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if !now.Before(p.quota.until) {
		p.quota.next = time.Time{}
	}
	p.quota.set(window, limit, now.Add(window))
	p.rearmLocked(now)
}

func (p *pacer) readyAt(now time.Time, cls paceClass) time.Time {
	free := p.last.Add(p.shortInterval(now))
	if cls != paceForeground {
		free = later(free, later(p.daily.readyAt(), p.quota.readyAt()))
	}
	return free
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func (p *pacer) depart(now time.Time) {
	if !p.last.IsZero() {
		// Cap stale samples so a lone request after idle time tells us
		// nothing about the previous sustained request rate.
		sample := min(now.Sub(p.last), time.Minute)
		p.spacing = (p.spacing*3 + sample) / 4
	}
	p.last = now
	p.daily.depart(now)
	p.quota.depart(now)
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// queuedAheadLocked counts waiters that will be sent before a new waiter of
// class cls.
func (p *pacer) queuedAheadLocked(cls paceClass) int {
	n := 0
	for c := paceClass(0); c <= cls; c++ {
		n += len(p.queue[c])
	}
	return n
}

// wait blocks until the caller may send. Foreground callers wait their turn
// unless ctx ends first or the turn falls after ctx's deadline. Background
// callers (grabs and searches) are refused with core.ErrIndexerHostBusy when
// their turn is more than maxBackgroundPaceWait away or would leave less
// than headroom before ctx's deadline, and give up with the same error when
// higher-priority work pushes them past either bound. A waiter that leaves
// gives its place back; departures stay at least interval apart.
func (p *pacer) wait(ctx context.Context, cls paceClass, headroom time.Duration) error {
	return p.waitTurn(ctx, cls, headroom, false)
}

// A Keep waiter first observes a possible turn without spending one.
// Admission checks the clock and higher priorities again at dispatch.
func (p *pacer) waitTurn(ctx context.Context, cls paceClass, headroom time.Duration, preview bool) error {
	p.mu.Lock()
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return err
	}
	now := time.Now()
	free := p.readyAt(now, cls)
	if p.queuedAheadLocked(cls) == 0 && !now.Before(free) {
		if !preview {
			p.depart(now)
		}
		p.mu.Unlock()
		return nil
	}
	if free.Before(now) {
		free = now
	}
	spacing := p.shortInterval(now)
	if cls != paceForeground {
		if now.Before(p.daily.readyAt()) {
			spacing = max(spacing, p.daily.interval)
		}
		if now.Before(p.quota.readyAt()) {
			spacing = max(spacing, p.quota.interval)
		}
	}
	turn := free.Add(time.Duration(p.queuedAheadLocked(cls)) * spacing)
	var giveUp time.Time
	dl, hasDL := ctx.Deadline()
	if cls != paceForeground {
		headroom = max(headroom, minPaceDeadlineHeadroom)
		giveUp = now.Add(maxBackgroundPaceWait)
		if hasDL {
			if limit := dl.Add(-headroom); limit.Before(giveUp) {
				giveUp = limit
			}
		}
		if turn.After(giveUp) {
			retry := max(time.Millisecond, turn.Sub(now))
			p.mu.Unlock()
			return &PacedBusyError{RetryAfter: retry}
		}
	} else if hasDL && turn.After(dl) {
		p.mu.Unlock()
		return &PacedBusyError{RetryAfter: max(time.Millisecond, turn.Sub(now))}
	}
	w := &paceWaiter{preview: preview, class: cls, ready: make(chan struct{})}
	p.queue[cls] = append(p.queue[cls], w)
	p.rearmLocked(now)
	p.mu.Unlock()

	var giveUpC <-chan time.Time
	if !giveUp.IsZero() {
		t := time.NewTimer(time.Until(giveUp))
		defer t.Stop()
		giveUpC = t.C
	}
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
		if p.leave(w) {
			return nil
		}
		return ctx.Err()
	case <-giveUpC:
		if p.leave(w) {
			return nil
		}
		return &PacedBusyError{RetryAfter: p.retryHint(cls)}
	}
}

// retryHint estimates the earliest available turn after a waiter leaves.
func (p *pacer) retryHint(cls paceClass) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	return max(time.Millisecond, p.readyAt(now, cls).Sub(now))
}

// leave takes w out of the queue. It reports true when w was granted a
// departure meanwhile; the caller may then go ahead.
func (p *pacer) leave(w *paceWaiter) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if w.granted {
		return true
	}
	q := p.queue[w.class]
	for i, x := range q {
		if x == w {
			p.queue[w.class] = append(q[:i:i], q[i+1:]...)
			p.rearmLocked(time.Now())
			break
		}
	}
	return false
}

func (p *pacer) rearmLocked(now time.Time) {
	p.timerID++
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	for cls, queue := range p.queue {
		if len(queue) == 0 {
			continue
		}
		d := p.readyAt(now, paceClass(cls)).Sub(now)
		id := p.timerID
		p.timer = time.AfterFunc(max(0, d), func() { p.fire(id) })
		return
	}
}

// fire grants the next departure to the first waiter of the highest priority.
func (p *pacer) fire(id uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.timerID != id {
		return
	}
	p.timer = nil
	now := time.Now()
	for cls := range p.queue {
		if len(p.queue[cls]) == 0 {
			continue
		}
		if now.Before(p.readyAt(now, paceClass(cls))) {
			break
		}
		w := p.queue[cls][0]
		p.queue[cls][0] = nil
		p.queue[cls] = p.queue[cls][1:]
		w.granted = true
		close(w.ready)
		if !w.preview {
			p.depart(now)
		}
		break
	}
	p.rearmLocked(now)
}

func (p *pacer) tryKeepDeparture(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	now := time.Now()
	cls := paceClassFor(ctx)
	if free := p.readyAt(now, cls); now.Before(free) || len(p.queue[paceForeground]) != 0 || (cls == paceSearch && len(p.queue[paceGrab]) != 0) {
		return &PacedBusyError{RetryAfter: max(time.Millisecond, free.Sub(now))}
	}
	p.depart(now)
	p.rearmLocked(now)
	return nil
}

// paceClassFor returns the pacer class of a request made under ctx: the
// lane table's Pace cell for paceLane. For one release the check it
// replaced, backgroundSearch, is reported to the lane shadow beside it.
func paceClassFor(ctx context.Context) paceClass {
	r := paceLane(ctx)
	cell := lane.Decide(r, lane.Pace, lane.Indexer)
	replaced := lane.Waits
	if backgroundSearch(ctx) {
		replaced = lane.Yields
	}
	lane.Shadow(lane.SitePace, paceShadowRead(ctx, r), lane.Pace, lane.Indexer, replaced)
	if cell == lane.Waits {
		return paceForeground
	}
	if grab, _ := ctx.Value(paceGrabKey{}).(bool); grab {
		return paceGrab
	}
	return paceSearch
}

type paceGrabKey struct{}

// withPaceGrab marks ctx's requests as downloads for the pacer.
func withPaceGrab(ctx context.Context) context.Context {
	return context.WithValue(ctx, paceGrabKey{}, true)
}

// paceHeadroom is the time a background request must still have before its
// deadline when its pacer turn comes: its adaptive timeout, and at least half
// the request ceiling. A paced request is never sent with less time than an
// unpaced one would be cut off at, so a pacer wait cannot turn into a
// timeout the breaker counts.
func (c *Client) paceHeadroom(ctx context.Context) time.Duration {
	ceiling := c.requestTimeout()
	return max(ceiling/2, c.searchBreaker(ctx).timeout(ceiling, c.adaptiveFloor()))
}
