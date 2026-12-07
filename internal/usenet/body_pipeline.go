package usenet

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/yenc"
)

type bodyKey struct {
	id, group string
	prio      core.Priority
}
type bodyFlight struct {
	key          bodyKey
	ctx          context.Context
	cancel       context.CancelFunc
	done         chan struct{}
	waiters      int
	shared       bool
	solo         bool  // a progressive BODY or a replay of an unreceived pipeline tail
	staleRetried bool  // one free fresh dial after a dropped idle socket
	started      bool  // BODY window flushed; guarded by bodyMu
	behind       bool  // pipelined behind a reply not yet received; guarded by bodyMu
	liveWaiters  int   // urgent callers sharing a transmitted speculative flight
	wire         int64 // bytes the BODY moved (worst case for an abandoned body); worker-owned until done
	part         *yenc.Part
	err          error

	// raised: a stream queued this read-ahead past its connections
	// (core.ReadAheadRaised). Set at creation under bodyMu.
	raised     bool
	raisedSlot bool // registered against the pool raised-flight limit

	// front closes when a tail's earlier reply arrives; made only for a
	// caller that waits on it. Guarded by bodyMu.
	front chan struct{}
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
// Active sharing uses the connection's existing idle and command deadlines; it
// does not impose the stream layer's queued-work hedge delay on an active transfer.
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
	part, wire, err = p.bodyOnce(ctx, key, true, progress)
	if err == errLeftTail {
		// A live socket freed while the shared tail still waited for the
		// reply ahead of it: fetch there.
		part, wire, err = p.bodyOnce(ctx, key, false, progress)
	}
	return part, wire, err
}

// errLeftTail is waitBody's report that a live caller left a speculative
// pipeline tail to fetch on a live socket of its own.
var errLeftTail = errors.New("usenet: left a pipelined tail")

func (p *pool) bodyOnce(ctx context.Context, key bodyKey, speculative bool, progress *core.ArticleProgress) (part *yenc.Part, wire int64, err error) {
	prio := key.prio
	// Joining transmitted work does not need another admission slot. In
	// particular, a speculative queue cannot delay this inexpensive join.
	p.bodyMu.Lock()
	if f := p.joinBodyLocked(key, speculative); f != nil {
		p.bodyMu.Unlock()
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
		p.bodyAdmission.Release(prio)
	} else {
		p.mu.Lock()
		if err := ctx.Err(); p.closed || raised && err != nil {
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
		fctx, cancel := context.WithCancel(base)
		f = &bodyFlight{key: key, ctx: fctx, cancel: cancel, done: make(chan struct{}), waiters: 1}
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
	key := p.bodyKeyFor(id, groups, prio)
	p.bodyMu.Lock()
	defer p.bodyMu.Unlock()
	return p.findBodyLocked(key, true) != nil
}

// joinBodyLocked never joins another priority until its commands are on the
// socket. A live join is retained if the speculative caller abandons its read.
func (p *pool) joinBodyLocked(key bodyKey, speculative bool) *bodyFlight {
	f := p.findBodyLocked(key, speculative)
	if f != nil {
		f.waiters++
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
				candidate := p.bodyFlights[bodyKey{id: key.id, group: key.group, prio: prio}]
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
	if p.leaveTail(ctx, key, f) {
		return nil, 0, errLeftTail
	}
	select {
	case <-ctx.Done():
		p.bodyMu.Lock()
		f.waiters--
		if key.prio == core.PriorityLive && f.key.prio != core.PriorityLive {
			f.liveWaiters--
		}
		// A BODY already sent for an article delivered by another fetch is
		// read and discarded rather than cut, which would break the socket.
		if f.waiters == 0 && !(f.started && errors.Is(context.Cause(ctx), core.ErrArticleSuperseded)) {
			f.cancel()
		}
		p.bodyMu.Unlock()
		return nil, maxEncodedBody(p.o.MaxArticleSize), ctx.Err()
	case <-f.done:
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
	// The tail is on the wire: left without waiters, it is read and dropped.
	return true
}

func (p *pool) completeBody(f *bodyFlight, part *yenc.Part, err error) {
	p.bodyMu.Lock()
	if p.bodyFlights[f.key] == f {
		delete(p.bodyFlights, f.key)
	}
	if f.raisedSlot {
		p.raisedBodies--
		p.signalRaisedLocked()
	}
	f.part, f.err = part, err
	f.cancel()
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
		c, err := p.get(f.ctx, prio)
		if err != nil {
			p.completeBody(f, nil, err)
			continue
		}
		batch := []*bodyFlight{f}
		depth := p.o.BodyPipelineDepth
		if prio == core.PriorityPrefetch || c.recoveryProbe != 0 || f.solo {
			depth = 1
		}
		// Never add speculative work to an occupied socket while more urgent work
		// waits. Already transmitted commands remain bounded and are not preempted.
		p.bodyMu.Lock()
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
				if candidate.raised && !candidate.solo && candidate.key.group == f.key.group &&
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
			if !candidate.raised && !candidate.solo && candidate.key.group == f.key.group && candidate.ctx.Err() == nil {
				batch = append(batch, candidate)
				q = slices.Delete(q, i, i+1)
			} else {
				i++
			}
		}
		p.bodyQueue[prio] = q
		p.bodyMu.Unlock()
		p.runBodyBatch(c, batch, prio)
	}
}

// runBodyBatch sends batch on c. A raised read-ahead BODY after the first is
// marked behind until the reply ahead of it arrives, for live reads to bypass.
func (p *pool) runBodyBatch(c *Conn, batch []*bodyFlight, prio core.Priority) {
	reused := c.uses > 0 || !c.idleSince.IsZero()
	c.uses += len(batch)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var alive atomic.Int32
	alive.Store(int32(len(batch)))
	stops := make([]func() bool, 0, len(batch))
	for _, f := range batch {
		stops = append(stops, context.AfterFunc(f.ctx, func() {
			if alive.Add(-1) == 0 {
				cancel()
			}
		}))
	}
	defer func() {
		for _, stop := range stops {
			stop()
		}
	}()
	start := time.Now()
	if group := batch[0].key.group; group != "" && c.CurrentGroup() != group {
		if err := c.Group(ctx, group); err != nil && !errors.Is(err, ErrNoSuchGroup) {
			err = p.commandFailed(c, err, reused, ctx)
			p.put(c, prio)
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
	lastReplayed := false
	beforeWire := c.wireBytes()
	mark := beforeWire
	batchStart := time.Now()
	opt := &yenc.DecodeOptions{MaxSize: p.o.MaxArticleSize}
	var report func(yenc.Header, []byte)
	if f := batch[0]; f.solo {
		if ctx, ok := f.ctx.(*progressiveBodyContext); ok {
			report = func(h yenc.Header, decoded []byte) {
				ctx.progress.Prefix(articlePart(&yenc.Part{Header: h}), decoded)
			}
		}
	}
	c.bodyPipelineStarted(ctx, ids, opt, report, func() {
		p.bodyMu.Lock()
		for j, f := range batch {
			f.started = true
			f.behind = j > 0 && f.raised
		}
		p.bodyMu.Unlock()
		if p.onBatchStarted != nil {
			p.onBatchStarted()
		}
	}, func(i int, part *yenc.Part, err error) {
		f := batch[i]
		if i+1 < len(batch) {
			p.bodyMu.Lock()
			next := batch[i+1]
			next.behind = false
			if next.front != nil {
				close(next.front)
				next.front = nil
			}
			p.bodyMu.Unlock()
		}
		bodyStarted := c.bodyStarted
		now := c.wireBytes()
		f.wire += now - mark
		mark = now
		if err != nil && bodyStarted {
			// An abandoned body's unread remainder is unknown.
			f.wire += maxEncodedBody(p.o.MaxArticleSize)
		}
		if err != nil {
			p.bodyMu.Lock()
			f.started = false
			p.bodyMu.Unlock()
		}
		if errors.Is(err, errPipelineUnanswered) && !f.solo && f.ctx.Err() == nil {
			f.solo = true
			replay = append(replay, f)
			lastReplayed = i == len(batch)-1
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
				lastReplayed = i == len(batch)-1
				return
			}
		} else {
			p.brk.bodyOK(c.recoveryProbe)
			c.recoveryProbe = 0
			p.articles.Add(1)
			p.latMu.Lock()
			p.latency.add(c.lastRTT)
			p.fetching.add(time.Since(start))
			if len(batch) == 1 && c.firstBodyMeasured {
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
		if i == len(batch)-1 {
			lastPart, lastErr = part, err
		} else {
			p.completeBody(f, part, err)
		}
	})
	if reused && !networkRecorded && lastErr == nil {
		p.noteBodyTransfer(c, c.wireBytes()-beforeWire, time.Since(batchStart))
	}
	p.put(c, prio)
	if len(replay) > 0 {
		p.requeueBodies(replay, prio)
	}
	if !lastReplayed {
		p.completeBody(batch[len(batch)-1], lastPart, lastErr)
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
	p.bodyMu.Lock()
	for _, f := range p.bodyFlights {
		f.cancel()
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

// A speculative tail that acquired a live waiter must replay at live priority;
// losing its predecessor cannot silently demote that viewer back into a queue.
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
	for _, f := range replay {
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
}
