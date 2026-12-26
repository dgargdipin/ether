package usenet

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"github.com/braedonsaunders/ether/internal/yenc"
)

type bodyKey struct {
	id, group   string
	prio        core.Priority
	decodeLimit int64
}
type bodyFlight struct {
	transfer     core.SourceTransfer
	key          bodyKey
	ctx          context.Context
	cancel       context.CancelCauseFunc
	done         chan struct{}
	waiters      int
	shared       bool
	solo         bool          // a progressive BODY or a replay of an unreceived pipeline tail
	yieldable    bool          // the caller that started this flight opted into preemption
	staleRetried bool          // one free fresh dial after a dropped idle socket
	started      bool          // BODY window flushed; guarded by bodyMu
	startedAt    time.Time     // when the BODY went on the wire; guarded by bodyMu
	behind       bool          // pipelined behind a reply not yet received; guarded by bodyMu
	liveWaiters  int           // urgent callers sharing a transmitted speculative flight
	abandonTimer *time.Timer   // defers cancelling a freshly-sent BODY while 222 is in transit; guarded by bodyMu
	wire         int64         // bytes the BODY moved (worst case for an abandoned body); worker-owned until done
	poolWait     time.Duration // time the worker waited for a connection; worker-owned until done
	part         *yenc.Part
	err          error

	// raised: a stream queued this read-ahead past its connections
	// (core.ReadAheadRaised). Set at creation under bodyMu.
	raised     bool
	raisedSlot bool // registered against the pool raised-flight limit

	// front closes when a tail's earlier reply arrives; made only for a
	// caller that waits on it. Guarded by bodyMu.
	front chan struct{}

	// Connection assignment ends spillover for this flight. Both fields are
	// guarded by bodyMu.
	connected     bool
	connecting    chan struct{}
	hasSlot       atomic.Bool
	abandoned     atomic.Bool
	firstBodyByte atomic.Bool
}

func (f *bodyFlight) stopAbandonTimerLocked() {
	if f.abandonTimer != nil {
		f.abandonTimer.Stop()
		f.abandonTimer = nil
	}
}

type progressiveBodyContext struct {
	context.Context
	progress *core.ArticleProgress
}

func (f *bodyFlight) reportProgress(progress *core.ArticleProgress) {
	f.ctx = &progressiveBodyContext{Context: f.ctx, progress: progress}
	f.solo = true
}

// body coalesces requests at the same priority. Live requests may also join an
// already transmitted speculative BODY, but bypass queued speculative copies.
// Playback bounds how long it shares a speculative transfer before using a
// live socket of its own.
// Each waiter can cancel independently; the last waiter cancels the work.
// Admission bounds queued metadata independently of connection count.
// wire is what the BODY moved off the socket, or the worst case for the
// provider's largest article when that is unknown (an abandoned body, or a
// waiter that left before the reply).
func (p *pool) body(ctx context.Context, id string, groups []string, prio core.Priority, progress *core.ArticleProgress) (part *yenc.Part, wire int64, err error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	prio = clampPriority(prio)
	key := p.bodyKeyFor(id, groups, prio)
	key.decodeLimit = articleDecodeLimit(ctx)
	part, wire, err = p.bodyOnce(ctx, key, !core.IndependentUsenetLive(ctx), progress)
	if prio == core.PriorityLive && err == errLeaveSpeculative {
		var retryWire int64
		part, retryWire, err = p.bodyOnce(ctx, key, false, progress)
		wire += retryWire
	}
	return part, wire, err
}

// errLeaveSpeculative requests an independent live BODY.
var errLeaveSpeculative = errors.New("usenet: left a speculative transfer")

const (
	playbackBodyShare       = 250 * time.Millisecond
	abandonedBodyStatusWait = 500 * time.Millisecond
)

var (
	errPrefetchYield    = errors.New("usenet: prefetch yielded to playback")
	errSpeculativePause = errors.New("usenet: speculative BODY paused after command timeout")
)

func (p *pool) bodyBackoff(prio core.Priority) error {
	if prio == core.PriorityPrefetch && time.Now().UnixNano() < p.speculativeBodyUntil.Load() {
		return errSpeculativePause
	}
	return nil
}

func (p *pool) noteBodyTimeout(ctx context.Context, err error) {
	if ctxErr(ctx) == nil && isTimeoutError(err) {
		p.speculativeBodyUntil.Store(time.Now().Add(p.o.BackoffMin).UnixNano())
	}
}

func (p *pool) bodyOnce(ctx context.Context, key bodyKey, speculative bool, progress *core.ArticleProgress) (part *yenc.Part, wire int64, err error) {
	prio := key.prio
	releaseClaim, _ := ctx.Value(bodySpillClaimKey{}).(func())
	// Joining transmitted work does not need another admission slot. In
	// particular, a speculative queue cannot delay this inexpensive join.
	p.bodyMu.Lock()
	if f := p.joinBodyLocked(key, speculative); f != nil {
		p.bodyMu.Unlock()
		if releaseClaim != nil {
			releaseClaim()
		}
		noteJoinedBody(ctx)
		return p.waitBody(ctx, key, f)
	}
	p.bodyMu.Unlock()
	if err := p.bodyAdmission.Acquire(ctx, prio); err != nil {
		return nil, 0, err
	}
	raised := prio == core.PriorityReadahead && core.ReadAheadRaised(ctx)
	p.bodyMu.Lock()
	f := p.joinBodyLocked(key, speculative)
	for f == nil && raised && p.raisedBodies >= p.raisedBodyLimit() {
		if p.raisedChanged == nil {
			p.raisedChanged = make(chan struct{})
		}
		changed := p.raisedChanged
		p.bodyMu.Unlock()
		select {
		case <-ctx.Done():
			p.bodyAdmission.Release(prio)
			return nil, 0, ctx.Err()
		case <-p.ctx.Done():
			p.bodyAdmission.Release(prio)
			return nil, 0, ErrPoolClosed
		case <-changed:
		}
		p.bodyMu.Lock()
		f = p.joinBodyLocked(key, speculative)
	}
	if f != nil {
		noteJoinedBody(ctx)
		p.bodyAdmission.Release(prio)
	} else {
		p.mu.Lock()
		if err := ctx.Err(); p.closed || err != nil {
			if p.closed {
				err = ErrPoolClosed
			}
			p.mu.Unlock()
			p.bodyMu.Unlock()
			p.bodyAdmission.Release(prio)
			return nil, 0, err
		}
		base := context.Background()
		if until := burstUntil(ctx); time.Now().Before(until) {
			base = context.WithValue(base, burstKey{}, until)
		}
		fctx, cancel := context.WithCancelCause(bodyFlightTraceContext(base, ctx))
		f = &bodyFlight{key: key, ctx: fctx, cancel: cancel, done: make(chan struct{}), waiters: 1}
		f.yieldable = prio == core.PriorityPrefetch && core.InterruptiblePrefetch(ctx)
		if progress != nil {
			f.reportProgress(progress)
		}
		if raised {
			f.raised, f.raisedSlot = true, true
			p.raisedBodies++
		}
		p.bodyFlights[key] = f
		p.bodyQueue[prio] = append(p.bodyQueue[prio], f)
		if p.bodyWorkers[prio] < p.targetLocked() {
			p.bodyWorkers[prio]++
			p.bodyWG.Add(1)
			go p.bodyWorker(prio)
		}
		p.mu.Unlock()
	}
	p.bodyMu.Unlock()
	if releaseClaim != nil {
		releaseClaim()
	}
	return p.waitBody(ctx, key, f)
}

// raisedBodyLimit bounds the local share even when enough stream work
// was admitted to fill multiple providers and routing concentrates it here.
func (p *pool) raisedBodyLimit() int {
	size := p.sem.stats().Size
	n := max(1, size-1)
	if size >= 2 && p.o.BodyPipelineDepth >= 2 && p.pipelinePays() {
		return n * 2
	}
	return n
}

// signalRaisedLocked wakes callers waiting to register a raised flight.
func (p *pool) signalRaisedLocked() {
	if p.raisedChanged != nil {
		close(p.raisedChanged)
		p.raisedChanged = nil
	}
}

func (p *pool) bodyKeyFor(id string, groups []string, prio core.Priority) bodyKey {
	key := bodyKey{id: id, prio: clampPriority(prio)}
	if p.o.UseGroup && len(groups) > 0 {
		key.group = groups[0]
	}
	return key
}

// joinable reports whether a BODY request would join work already in flight
// here rather than start its own.
func (p *pool) joinable(id string, groups []string, prio core.Priority) bool {
	return p.joinableLimited(id, groups, prio, 0)
}

func (p *pool) joinableLimited(id string, groups []string, prio core.Priority, limit int64) bool {
	key := p.bodyKeyFor(id, groups, prio)
	key.decodeLimit = limit
	p.bodyMu.Lock()
	defer p.bodyMu.Unlock()
	return p.findBodyLocked(key, true) != nil
}

// joinBodyLocked never joins another priority until its commands are on the
// socket. A live join is retained if the speculative caller abandons its read.
func (p *pool) joinBodyLocked(key bodyKey, speculative bool) *bodyFlight {
	f := p.findBodyLocked(key, speculative)
	if f != nil {
		f.stopAbandonTimerLocked()
		f.waiters++
		f.abandoned.Store(false)
		f.shared = true
		if key.prio == core.PriorityLive && f.key.prio != core.PriorityLive {
			f.liveWaiters++
		}
	}
	return f
}

// findBodyLocked is the flight key would join, if any; speculative allows a
// live key to join transmitted speculative work. bodyMu must be held.
func (p *pool) findBodyLocked(key bodyKey, speculative bool) *bodyFlight {
	f := p.bodyFlights[key]
	if f == nil || f.ctx.Err() != nil {
		f = nil
		if key.prio == core.PriorityLive && speculative {
			for prio := core.PriorityReadahead; prio <= core.PriorityPrefetch; prio++ {
				candidate := p.bodyFlights[bodyKey{id: key.id, group: key.group, prio: prio, decodeLimit: key.decodeLimit}]
				if candidate != nil && candidate.started && candidate.ctx.Err() == nil {
					f = candidate
					break
				}
			}
		}
	}
	return f
}

func (p *pool) waitBody(ctx context.Context, key bodyKey, f *bodyFlight) (*yenc.Part, int64, error) {
	defer f.transfer.Watch(ctx)()
	wait := ctx
	// Playback admission is also present for clients that opt out of
	// playback telemetry. They need the same latency bound.
	if key.prio == core.PriorityLive && f.key.prio != core.PriorityLive &&
		(core.UsenetRead(ctx) != nil || core.PlaybackReadFrom(ctx).PlayID != "") {
		p.bodyMu.Lock()
		until := f.startedAt.Add(playbackBodyShare)
		p.bodyMu.Unlock()
		var cancel context.CancelFunc
		wait, cancel = context.WithDeadline(ctx, until)
		defer cancel()
	}
	if p.leaveTail(wait, key, f) {
		return nil, 0, errLeaveSpeculative
	}
	canSpill, _ := ctx.Value(bodyCapacitySpillKey{}).(func(undo bool) bool)
	var connected <-chan struct{}
	if canSpill != nil && key.prio == f.key.prio {
		p.bodyMu.Lock()
		if !f.connected {
			if f.connecting == nil {
				f.connecting = make(chan struct{})
			}
			connected = f.connecting
		}
		p.bodyMu.Unlock()
	}
	for {
		var capacity <-chan struct{}
		if connected != nil {
			capacity = p.bodyCapacityWake()
			if wait.Err() == nil && !f.hasSlot.Load() && p.bodyAtConnectionLimit() && canSpill(false) {
				p.bodyMu.Lock()
				if !f.connected && !f.hasSlot.Load() && f.ctx.Err() == nil {
					f.waiters--
					if f.waiters == 0 {
						f.stopAbandonTimerLocked()
						f.cancel(errBodyCapacitySpill)
					}
					p.bodyMu.Unlock()
					return nil, 0, errBodyCapacitySpill
				}
				p.bodyMu.Unlock()
				canSpill(true) // the flight stays here; free the backup claim now
			}
		}
		select {
		case <-connected:
			connected = nil
		case <-capacity:
		case <-wait.Done():
			cause := context.Cause(ctx)
			leavingSpeculative := ctx.Err() == nil
			p.bodyMu.Lock()
			f.waiters--
			if key.prio == core.PriorityLive && f.key.prio != core.PriorityLive {
				f.liveWaiters--
			}
			// A BODY already sent for an article delivered by another fetch is
			// read and discarded rather than cut, which would break the socket.
			// When a transmitted BODY's 222 reply is still in transit across a
			// high-RTT link, give it a brief window to arrive and enter the
			// bounded body drain reader so the pooled socket outlives the
			// cancelled attempt.
			if f.waiters == 0 {
				f.abandoned.Store(true)
				if !(f.started && errors.Is(cause, core.ErrArticleSuperseded)) {
					if f.started && !f.firstBodyByte.Load() && p.canDeferAbandonedBodyCancelLocked(cause, leavingSpeculative) {
						if delay := abandonedBodyStatusWait - time.Since(f.startedAt); delay > 0 {
							f.stopAbandonTimerLocked()
							f.abandonTimer = time.AfterFunc(delay, func() {
								p.bodyMu.Lock()
								shouldCancel := f.waiters == 0 && f.abandoned.Load()
								f.abandonTimer = nil
								p.bodyMu.Unlock()
								if shouldCancel {
									f.cancel(cause)
								}
							})
						} else {
							f.cancel(cause)
						}
					} else {
						f.cancel(cause)
					}
				}
			}
			p.bodyMu.Unlock()
			if leavingSpeculative {
				return nil, maxEncodedBody(p.o.MaxArticleSize), errLeaveSpeculative
			}
			return nil, maxEncodedBody(p.o.MaxArticleSize), ctx.Err()
		case <-f.done:
			if out, ok := ctx.Value(poolWaitKey{}).(*time.Duration); ok && out != nil {
				*out = f.poolWait
			}
			if err := ctx.Err(); err != nil {
				return nil, f.wire, err
			}
			if f.shared && f.part != nil {
				// Consumers historically own the returned bytes. Dedup must not introduce
				// aliasing between viewers, including one mutating while another reads.
				part := *f.part
				part.Data = bytes.Clone(part.Data)
				return &part, f.wire, f.err
			}
			return f.part, f.wire, f.err
		}
	}
}

// leaveTail races a live caller sharing a speculative pipeline tail against
// acquiring the next live socket: if one frees while the reply ahead of the
// tail is still outstanding, the caller leaves the tail (true) to fetch there,
// as it would have had the tail still been queued.
func (p *pool) leaveTail(ctx context.Context, key bodyKey, f *bodyFlight) bool {
	if key.prio != core.PriorityLive || f.key.prio == core.PriorityLive {
		return false
	}
	p.bodyMu.Lock()
	if !f.behind {
		p.bodyMu.Unlock()
		return false
	}
	if f.front == nil {
		f.front = make(chan struct{})
	}
	front := f.front
	p.bodyMu.Unlock()
	actx, cancel := context.WithCancel(ctx)
	got := make(chan error, 1)
	go func() { got <- p.sem.Acquire(actx, core.PriorityLive) }()
	received, won := false, false
	select {
	case err := <-got:
		received, won = true, err == nil
	case <-front:
	case <-f.done:
	case <-ctx.Done():
	}
	cancel()
	if !received {
		if err := <-got; err == nil {
			p.sem.Release(core.PriorityLive)
		}
		return false
	}
	if !won {
		return false
	}
	p.sem.Release(core.PriorityLive)
	p.bodyMu.Lock()
	defer p.bodyMu.Unlock()
	if !f.behind {
		return false
	}
	f.waiters--
	f.liveWaiters--
	// The tail is on the wire: left without waiters, drain it within budget.
	f.abandoned.Store(f.waiters == 0)
	return true
}

func (p *pool) completeBody(f *bodyFlight, part *yenc.Part, err error) {
	p.bodyMu.Lock()
	f.stopAbandonTimerLocked()
	if p.bodyFlights[f.key] == f {
		delete(p.bodyFlights, f.key)
	}
	if f.raisedSlot {
		p.raisedBodies--
		p.signalRaisedLocked()
	}
	f.part, f.err = part, err
	f.cancel(nil)
	close(f.done)
	p.bodyMu.Unlock()
	p.bodyAdmission.Release(f.key.prio)
}

func (p *pool) bodyWorker(prio core.Priority) {
	defer p.bodyWG.Done()
	claimed := false
	for {
		p.bodyMu.Lock()
		if claimed {
			p.bodyClaimed[prio]--
		}
		q := p.bodyQueue[prio]
		if len(q) == 0 {
			p.bodyWorkers[prio]--
			p.bodyMu.Unlock()
			return
		}
		f := q[0]
		q[0] = nil
		p.bodyQueue[prio] = q[1:]
		p.bodyClaimed[prio]++
		claimed = true
		p.bodyMu.Unlock()
		if err := f.ctx.Err(); err != nil {
			p.completeBody(f, nil, err)
			continue
		}
		waitStart := debuggate.Start(f.ctx, p.log)
		if waitStart.IsZero() && telemetry.Enabled() {
			waitStart = time.Now()
		}
		commandCtx := context.Background()
		getCtx := f.ctx
		var yield context.CancelCauseFunc
		var yieldPtr *context.CancelCauseFunc
		if prio == core.PriorityPrefetch && f.yieldable {
			commandCtx, yield = context.WithCancelCause(f.ctx)
			getCtx, yieldPtr = commandCtx, &yield
		}
		c, err := p.getFor(getCtx, prio, f, yieldPtr, f.staleRetried)
		if !waitStart.IsZero() {
			f.poolWait = time.Since(waitStart)
		}
		if err != nil {
			yielded := context.Cause(getCtx) == errPrefetchYield
			if yield != nil {
				yield(nil)
			}
			if yielded {
				p.requeueBodies([]*bodyFlight{f}, prio)
				continue
			}
			p.completeBody(f, nil, err)
			continue
		}
		if err := p.bodyBackoff(prio); err != nil {
			p.put(c, prio)
			if yield != nil {
				yield(nil)
			}
			p.completeBody(f, nil, err)
			continue
		}
		batch := []*bodyFlight{f}
		depth := p.o.BodyPipelineDepth
		if prio == core.PriorityPrefetch || c.recoveryProbe != 0 || f.solo {
			depth = 1
		}
		// Never add speculative work to an occupied socket while more urgent work
		// waits. Prefetch runs one command at a time so playback can reclaim its socket.
		p.bodyMu.Lock()
		if err := f.ctx.Err(); err != nil {
			p.bodyMu.Unlock()
			p.put(c, prio)
			if yield != nil {
				yield(nil)
			}
			p.completeBody(f, nil, err)
			continue
		}
		ss := p.sem.stats()
		if prio == core.PriorityReadahead {
			if !time.Now().Before(burstUntil(f.ctx)) {
				depth = min(depth, 2)
			}
			if ss.Size < 2 {
				depth = 1
			}
		}
		admission := p.bodyAdmission.stats()
		for higher := core.PriorityLive; higher < prio; higher++ {
			if len(p.bodyQueue[higher]) > 0 || ss.Waiting[higher] > 0 || admission.Waiting[higher] > 0 {
				depth = 1
			}
		}
		q = p.bodyQueue[prio]
		// Workers started for queued flights but not yet holding one will each
		// take a flight onto its own socket. While the semaphore has a slot for
		// them, leave them that work: pipelining it here would stall it behind
		// this socket's earlier replies while a parallel connection sits free.
		spare := min(p.bodyWorkers[prio]-p.bodyClaimed[prio], p.sem.available(prio, burstUntil(f.ctx)))
		extra := len(q) - spare
		// Streams queue read-ahead past their connections only for
		// providers whose round trip passed the gate: this one pipelines
		// such raised BODYs only if it passed too, repair bursts included.
		// Other read-ahead batches as it always did.
		paysKnown, pays := false, false
		closedTo := func(fl *bodyFlight) bool {
			if !fl.raised {
				return false
			}
			if !paysKnown {
				paysKnown, pays = true, p.pipelinePays()
			}
			return !pays
		}
		if f.raised {
			depth = min(depth, 2)
			if depth > 1 && extra > 0 && closedTo(f) {
				depth = 1
			}
		}
		if depth > 1 && extra > 0 && prio == core.PriorityReadahead && (f.raised || p.raisedBodies > 0) {
			// Leave the oldest queued work for a socket's first reply.
			// A raised tail is the furthest speculative work in the queue.
			for i := len(q) - 1; i >= spare; i-- {
				candidate := q[i]
				if candidate.raised && !candidate.solo && candidate.key.group == f.key.group && candidate.key.decodeLimit == f.key.decodeLimit &&
					candidate.ctx.Err() == nil && !closedTo(candidate) {
					batch = append(batch, candidate)
					q = slices.Delete(q, i, i+1)
					depth = 2
					break
				}
			}
		}
		for i := 0; i < len(q) && len(batch) < depth && len(batch) <= extra; {
			candidate := q[i]
			if !candidate.raised && !candidate.solo && candidate.key.group == f.key.group && candidate.key.decodeLimit == f.key.decodeLimit && candidate.ctx.Err() == nil {
				batch = append(batch, candidate)
				q = slices.Delete(q, i, i+1)
			} else {
				i++
			}
		}
		p.bodyQueue[prio] = q
		for _, flight := range batch {
			flight.connected = true
			if flight.connecting != nil {
				close(flight.connecting)
				flight.connecting = nil
			}
		}
		p.bodyMu.Unlock()
		p.runBodyBatchContext(commandCtx, c, batch, prio, depth)
		if yield != nil {
			yield(nil)
		}
	}
}

// canDrainBody checks work that could use the released socket, including
// queued work whose worker has yet to reach the connection semaphore.
func (p *pool) canDrainBody() bool {
	if p.ctx.Err() != nil || p.abortCtx.Err() != nil {
		return false
	}
	p.bodyMu.Lock()
	defer p.bodyMu.Unlock()
	return p.canDrainBodyLocked()
}

func (p *pool) canDrainBodyLocked() bool {
	return p.ctx.Err() == nil && p.abortCtx.Err() == nil &&
		len(p.bodyQueue[core.PriorityLive]) == 0 &&
		p.sem.stats().Waiting[core.PriorityLive] == 0 &&
		p.bodyAdmission.stats().Waiting[core.PriorityLive] == 0
}

func (p *pool) canDeferAbandonedBodyCancelLocked(cause error, leavingSpeculative bool) bool {
	if errors.Is(cause, errPrimaryHedged) || errors.Is(cause, errPrefetchYield) || errors.Is(cause, errBodyCapacitySpill) {
		return false
	}
	// A caller whose deadline expired waited its full budget without the
	// server producing the 222 reply. Deferring the flight cancel would
	// hold this connection's semaphore slot (and count it active) after
	// the caller was released, hiding a slow socket instead of closing
	// it. Only a caller that changed its mind early (plain cancellation,
	// e.g. a superseded attempt) may let the in-transit reply land; a
	// deadline expiry cancels the flight now so the interrupted socket
	// is discarded and its slot and live count are released.
	if errors.Is(cause, context.DeadlineExceeded) {
		return false
	}
	if leavingSpeculative && p.sem.available(core.PriorityLive, time.Time{}) == 0 {
		return false
	}
	return p.canDrainBodyLocked()
}

// takeBodyTail uses an existing slot and leaves queued work for free sockets
// and higher priorities. Prefetch, solo work and recovery probes use depth one.
func (p *pool) takeBodyTail(prio core.Priority, key bodyKey, until time.Time, depth, outstanding int) *bodyFlight {
	if p.ctx.Err() != nil || p.brk.allow() != nil {
		return nil
	}
	p.bodyMu.Lock()
	defer p.bodyMu.Unlock()
	p.mu.Lock()
	canRefill := !p.closed && p.live-p.limit.dialing <= p.effectiveLocked()
	p.mu.Unlock()
	if !canRefill {
		return nil
	}
	ss, admission := p.sem.stats(), p.bodyAdmission.stats()
	if prio == core.PriorityReadahead && (ss.Size < 2 || outstanding >= 2 && !time.Now().Before(until)) {
		return nil
	}
	for higher := core.PriorityLive; higher < prio; higher++ {
		if len(p.bodyQueue[higher]) > 0 || ss.Waiting[higher] > 0 || admission.Waiting[higher] > 0 {
			return nil
		}
	}
	q := p.bodyQueue[prio]
	spare := min(p.bodyWorkers[prio]-p.bodyClaimed[prio], p.sem.available(prio, until))
	matches := func(f *bodyFlight) bool {
		return !f.solo && f.key.group == key.group && f.key.decodeLimit == key.decodeLimit && f.ctx.Err() == nil
	}
	index := -1
	if prio == core.PriorityReadahead && depth == 2 && p.raisedBodies > 0 && p.pipelinePays() {
		for i := len(q) - 1; i >= spare; i-- {
			if q[i].raised && matches(q[i]) {
				index = i
				break
			}
		}
	}
	if index < 0 {
		for i := 0; i < len(q)-spare; i++ {
			if !q[i].raised && matches(q[i]) {
				index = i
				break
			}
		}
	}
	if index < 0 {
		return nil
	}
	f := q[index]
	p.bodyQueue[prio] = slices.Delete(q, index, index+1)
	f.connected = true
	if f.connecting != nil {
		close(f.connecting)
		f.connecting = nil
	}
	return f
}

// runBodyBatch sends batch on c. A raised read-ahead BODY after the first is
// marked behind until the reply ahead of it arrives, for live reads to bypass.
func (p *pool) runBodyBatch(c *Conn, batch []*bodyFlight, prio core.Priority) {
	p.runBodyBatchContext(context.Background(), c, batch, prio, len(batch))
}

func (p *pool) runBodyBatchContext(parent context.Context, c *Conn, batch []*bodyFlight, prio core.Priority, depth int) {
	reused := c.uses > 0 || !c.idleSince.IsZero()
	c.uses += len(batch)
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	stopAbort := context.AfterFunc(p.abortCtx, func() {
		cancel(nil)
		_ = c.nc.SetDeadline(aLongTimeAgo)
	})
	defer stopAbort()
	var alive atomic.Int32
	stops := make([]func() bool, 0, len(batch))
	watch := func(f *bodyFlight) {
		alive.Add(1)
		stops = append(stops, context.AfterFunc(f.ctx, func() {
			if alive.Add(-1) == 0 {
				cancel(context.Cause(f.ctx))
			}
		}))
	}
	// Register the initial window before any cancellation can take it to zero.
	alive.Store(1)
	for _, f := range batch {
		watch(f)
	}
	if alive.Add(-1) == 0 {
		cancel(nil)
	}
	defer func() {
		for _, stop := range stops {
			stop()
		}
	}()
	start := time.Now()
	if group := batch[0].key.group; group != "" && c.CurrentGroup() != group {
		if err := c.Group(ctx, group); err != nil && !errors.Is(err, ErrNoSuchGroup) {
			p.noteBodyTimeout(ctx, err)
			err = p.commandFailed(c, err, reused, ctx)
			p.put(c, prio)
			if context.Cause(ctx) == errPrefetchYield {
				p.requeueBodies(batch, prio)
				return
			}
			if p.requeueStale(batch, err, prio) {
				return
			}
			for _, f := range batch {
				p.completeBody(f, nil, err)
			}
			return
		}
	}
	ids := make([]string, len(batch))
	for i, f := range batch {
		ids[i] = f.key.id
	}
	p.bodyBatches.Add(1)
	if len(batch) > 1 {
		p.bodyPipelined.Add(int64(len(batch)))
	}
	// One broken transport counts once toward the breaker, however many BODY
	// replies it strands. Missing or corrupt articles are isolated per reply.
	networkRecorded := false
	var lastPart *yenc.Part
	var lastErr error
	var replay []*bodyFlight
	var timedOutTail bool
	lastReplayed := false
	wire := newBodyWire(c)
	beforeWire := wire.mark
	var spans []*bodySpan
	if telemetry.Enabled() {
		spans = make([]*bodySpan, len(batch))
		for i, f := range batch {
			spans[i] = beginBodySpan(f.ctx, p, prio, false)
		}
	}
	batchStart := time.Now()
	limit := batch[0].key.decodeLimit
	opt := &yenc.DecodeOptions{MaxSize: articleDecodeSize(p.o.MaxArticleSize, limit)}
	var report func(yenc.Header, []byte)
	if f := batch[0]; f.solo {
		if ctx, ok := f.ctx.(*progressiveBodyContext); ok {
			report = func(h yenc.Header, decoded []byte) {
				ctx.progress.Prefix(articlePart(&yenc.Part{Header: h}), decoded)
			}
		}
	}
	key := batch[0].key
	until := burstUntil(batch[0].ctx)
	pipelined := len(batch) > 1
	next := func(outstanding int) (string, func(error)) {
		f := p.takeBodyTail(prio, key, until, depth, outstanding)
		if f == nil {
			return "", nil
		}
		return f.key.id, func(err error) {
			if errors.Is(err, ErrInvalidMessageID) {
				p.completeBody(f, nil, err)
				return
			}
			batch = append(batch, f)
			watch(f)
			if spans != nil {
				spans = append(spans, beginBodySpan(f.ctx, p, prio, false))
			}
			if err != nil {
				return // the pipeline will report this tail as unanswered
			}
			p.bodyMu.Lock()
			f.started, f.behind, f.startedAt = true, f.raised, time.Now()
			p.bodyMu.Unlock()
			c.uses++
			if !pipelined {
				p.bodyPipelined.Add(1)
				pipelined = true
			}
			p.bodyPipelined.Add(1)
		}
	}
	// Keep the rolling window separate from the caller's initial batch.
	batch = slices.Clone(batch)
	firstFlight := batch[0]
	c.wireConn.onRead = firstFlight.transfer.Receive
	c.bodyInput.onReady = func() { firstFlight.firstBodyByte.Store(true) }
	c.bodyPipelineStarted(ctx, ids, opt, report, func() {
		p.bodyMu.Lock()
		for j, f := range batch {
			f.started = true
			f.startedAt = time.Now()
			f.behind = j > 0 && f.raised
		}
		p.bodyMu.Unlock()
		if p.onBatchStarted != nil {
			p.onBatchStarted()
		}
	}, depth, next, func() bool { return batch[0].abandoned.Load() }, func() bool {
		return !errors.Is(context.Cause(batch[0].ctx), errPrimaryHedged) && p.canDrainBody()
	}, func(i int, part *yenc.Part, err error) {
		f := batch[0]
		last := len(batch) == 1
		if !last {
			defer func() {
				batch[0] = nil
				batch = batch[1:]
				if stops[0]() && alive.Add(-1) == 0 {
					cancel(context.Cause(batch[0].ctx))
				}
				stops[0] = nil
				stops = stops[1:]
				if spans != nil {
					spans[0] = nil
					spans = spans[1:]
				}
			}()
		}
		if !last {
			nextFlight := batch[1]
			c.wireConn.onRead = nextFlight.transfer.Receive
			c.bodyInput.onReady = func() { nextFlight.firstBodyByte.Store(true) }
		} else {
			c.wireConn.onRead = nil
			c.bodyInput.onReady = nil
		}
		err = articleDecodeError(err, p.o.MaxArticleSize, limit)
		if !last {
			p.bodyMu.Lock()
			next := batch[1]
			next.behind = false
			if next.front != nil {
				close(next.front)
				next.front = nil
			}
			p.bodyMu.Unlock()
		}
		bodyStarted := c.bodyStarted
		var span *bodySpan
		if spans != nil {
			span = spans[0]
		}
		f.wire += span.end(f.ctx, &wire, part, f.poolWait, err)
		if err != nil && bodyStarted {
			// An abandoned body's unread remainder is unknown.
			f.wire += maxEncodedBody(p.o.MaxArticleSize)
		}
		if err != nil && context.Cause(ctx) == errPrefetchYield {
			// Release the socket before replaying. The semaphore serves queued
			// playback first, and requeueBodies promotes any joined live reader.
			p.commandFailed(c, err, false, ctx)
			replay = append(replay, f)
			lastReplayed = last
			return
		}
		if err != nil {
			p.bodyMu.Lock()
			f.stopAbandonTimerLocked()
			f.started = false
			f.firstBodyByte.Store(false)
			p.bodyMu.Unlock()
		}
		if errors.Is(err, errPipelineUnanswered) && !f.solo && f.ctx.Err() == nil {
			f.solo = true
			replay = append(replay, f)
			timedOutTail = timedOutTail || isTimeoutError(err)
			lastReplayed = last
			return
		}
		if err != nil {
			if errors.Is(err, ErrNoSuchArticle) {
				p.bodyMisses.Add(1)
				var pe *ProtocolError
				if errors.As(err, &pe) && pe.Code == 451 {
					p.bodyTakedowns.Add(1)
				}
			}
			network := isNetworkError(err) || errors.Is(err, ErrServiceUnavailable) || errors.Is(err, ErrConnBroken)
			if !network || !networkRecorded {
				p.noteBodyTimeout(ctx, err)
				// A mid-body drop says nothing about idle siblings. Only the
				// first reply on a reused socket can expose a stale idle pool.
				err = p.commandFailed(c, err, reused && i == 0 && !bodyStarted, ctx)
				if network {
					networkRecorded = true
				}
			}
			if errors.Is(err, errStaleReuse) && !f.staleRetried && f.ctx.Err() == nil {
				f.staleRetried = true
				replay = append(replay, f)
				lastReplayed = last
				return
			}
		} else {
			p.brk.bodyOK(c.recoveryProbe)
			c.recoveryProbe = 0
			p.articles.Add(1)
			p.latMu.Lock()
			p.latency.add(c.lastRTT)
			p.fetching.add(time.Since(f.startedAt))
			if c.firstBodyMeasured {
				p.firstByte.add(c.firstBody)
			}
			if i == 0 {
				p.addSoloLocked(c.lastRTT, time.Since(start))
			}
			p.latMu.Unlock()
		}
		p.statTrust.noteBodyResult(f.key.id, err, bodyStarted, f.ctx)
		if f.ctx.Err() != nil {
			err = f.ctx.Err()
			part = nil
		}
		if last {
			lastPart, lastErr = part, err
		} else {
			p.completeBody(f, part, err)
		}
	})
	c.wireConn.onRead = nil
	c.bodyInput.onReady = nil
	if reused && !networkRecorded && !lastReplayed && lastErr == nil {
		p.noteBodyTransfer(c, c.wireBytes()-beforeWire, time.Since(batchStart))
	}
	p.put(c, prio)
	if timedOutTail {
		timer := time.NewTimer(p.o.BackoffMin)
		select {
		case <-p.ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
	if len(replay) > 0 {
		p.requeueBodies(replay, prio)
	}
	if !lastReplayed {
		p.completeBody(batch[0], lastPart, lastErr)
	}
}

// Resizing can expose more connection capacity without another incoming request.
// Wake existing queued work immediately rather than keeping it on the old number
// of socket workers until the next request happens to arrive.
func (p *pool) wakeBodyWorkers() {
	p.bodyMu.Lock()
	defer p.bodyMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.startBodyWorkersLocked()
	p.signalRaisedLocked()
}

// bodyMu and mu must be held; Add stays serialized with pool close/Wait.
func (p *pool) startBodyWorkersLocked() {
	for prio := core.PriorityLive; prio <= core.PriorityPrefetch; prio++ {
		n := min(len(p.bodyQueue[prio]), p.targetLocked()-p.bodyWorkers[prio])
		for i := 0; i < n; i++ {
			p.bodyWorkers[prio]++
			p.bodyWG.Add(1)
			go p.bodyWorker(prio)
		}
	}
}

func (p *pool) hasBodyWork() bool {
	p.bodyMu.Lock()
	defer p.bodyMu.Unlock()
	return len(p.bodyFlights) > 0 || p.bodyWorkers[0]+p.bodyWorkers[1]+p.bodyWorkers[2] > 0
}

func (p *pool) cancelBodies() {
	p.abortCancel()
	p.bodyMu.Lock()
	for _, f := range p.bodyFlights {
		f.stopAbandonTimerLocked()
		f.cancel(nil)
	}
	p.bodyMu.Unlock()
}

func (p *pool) abortBodies() {
	p.cancelBodies()
	p.bodyWG.Wait()
}

// requeueStale gives each flight one fresh dial after a dropped idle socket.
// Flights that already had that retry, or whose caller is gone, are completed
// with err. It reports whether err was a stale reuse so the caller does not
// complete the requeued flights a second time.
func (p *pool) requeueStale(batch []*bodyFlight, err error, prio core.Priority) bool {
	if !errors.Is(err, errStaleReuse) {
		return false
	}
	var again []*bodyFlight
	for _, f := range batch {
		if f.staleRetried || f.ctx.Err() != nil {
			p.completeBody(f, nil, err)
			continue
		}
		f.staleRetried = true
		again = append(again, f)
	}
	if len(again) > 0 {
		p.requeueBodies(again, prio)
	}
	return true
}

// Speculative work that acquired a live waiter must replay at live priority
// so the viewer can keep waiting for the same flight.
func (p *pool) requeueBodies(replay []*bodyFlight, prio core.Priority) {
	p.bodyMu.Lock()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		p.bodyMu.Unlock()
		for _, f := range replay {
			p.completeBody(f, nil, ErrPoolClosed)
		}
		return
	}
	var queues [numPriorities][]*bodyFlight
	var abandoned []*bodyFlight
	for _, f := range replay {
		f.stopAbandonTimerLocked()
		f.started = false
		f.firstBodyByte.Store(false)
		if f.waiters == 0 || f.ctx.Err() != nil {
			f.cancel(nil)
			abandoned = append(abandoned, f)
			continue
		}
		priority := prio
		if f.liveWaiters > 0 {
			priority = core.PriorityLive
		}
		queues[priority] = append(queues[priority], f)
	}
	for priority, q := range queues {
		if len(q) > 0 {
			p.bodyQueue[priority] = append(q, p.bodyQueue[priority]...)
		}
	}
	p.startBodyWorkersLocked()
	p.mu.Unlock()
	p.bodyMu.Unlock()
	for _, f := range abandoned {
		p.completeBody(f, nil, f.ctx.Err())
	}
}
