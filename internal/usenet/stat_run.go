package usenet

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// One StatStream pass over one provider (a statRun). Instead of splitting the
// articles into one fixed chunk per connection up front, the pass keeps a
// shared queue that every worker pulls shallow batches from, and each batch's
// answers are reported as soon as they arrive, so one slow or freshly dialled
// connection holds only the batch it is answering. Viewer-facing passes also:
//
//   - borrow connections that sit idle right now beyond the usual live fan-out
//     (liveStatFanout), only while the provider has no BODY work, no viewer
//     slot in use and nobody queued; such a worker takes its slot without
//     waiting and never dials, and stops at the first batch it cannot start
//     that way;
//   - re-send the unanswered ids of a straggling batch, one id per idle
//     connection of the same provider, once answers stop arriving for about
//     three median batch times (statHedgeMin..statHedgeMax); first answer
//     wins.
//
// Which articles are asked, of which provider, and what an answer means are
// unchanged: a re-send asks the same provider again, and a 430 is counted
// once per provider and article.

const (
	statHedgeMin = 250 * time.Millisecond
	statHedgeMax = 750 * time.Millisecond
	// statHedgeRetry spaces another try of a re-send that found no idle
	// connection, so an idle worker does not spin on it.
	statHedgeRetry = 25 * time.Millisecond

	// statPipeSamples recent clean multi-STAT batches, all answered
	// together and none older than statPipeWindow, open the deeper live
	// STAT depth (liveStatTogetherLimit). One batch answered one command
	// after another closes it again.
	statPipeSamples = 6
	statPipeWindow  = 10 * time.Minute
)

// errStatNoSpare is returned to a borrowing STAT worker that could not take
// an idle connection without waiting. It is never a provider error.
var errStatNoSpare = errors.New("usenet: no idle connection to borrow for STAT")

type statBorrowKey struct{}

// withStatBorrow marks ctx so pool.get only takes a free slot and an idle
// connection, never waiting in the slot queue and never dialling.
func withStatBorrow(ctx context.Context) context.Context {
	return context.WithValue(ctx, statBorrowKey{}, true)
}

func isStatBorrow(ctx context.Context) bool {
	b, _ := ctx.Value(statBorrowKey{}).(bool)
	return b
}

// borrowIdle is get for a borrowing STAT worker: a slot only if one is free
// with nobody of the same or a more urgent class queued, and only an idle
// connection.
func (p *pool) borrowIdle(prio core.Priority) (*Conn, error) {
	if err := p.brk.idleAllowed(); err != nil {
		return nil, err
	}
	if !p.sem.TryAcquire(prio) {
		return nil, errStatNoSpare
	}
	c, err := p.takeIdle()
	if c == nil {
		p.sem.Release(prio)
		if err == nil {
			err = errStatNoSpare
		}
		return nil, err
	}
	return c, nil
}

// statIdleConns is how many open connections sit idle right now.
func (p *pool) statIdleConns() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.idle)
}

// statCanBorrow reports whether a STAT worker may borrow an idle connection
// now. extra workers (beyond the usual fan-out) also need the provider to be
// free of streaming: no BODY work and no viewer slot in use.
func (p *pool) statCanBorrow(prio core.Priority, extra bool) bool {
	s := p.sem.stats()
	if s.Waiting[core.PriorityLive]+s.Waiting[core.PriorityReadahead] > 0 {
		return false
	}
	if extra && (s.Live > 0 || p.hasBodyWork()) {
		return false
	}
	return p.statIdleConns() > 0 && p.spare(prio, time.Time{}) > 0
}

// statPipeGate learns whether a provider answers a pipelined STAT batch
// together (its last reply arrives soon after its first) or serves the
// commands one after another.
type statPipeGate struct {
	mu      sync.Mutex
	samples [statPipeSamples]statPipeSample
	next    int
	now     func() time.Time // tests
}

type statPipeSample struct {
	at       time.Time
	together bool
}

func (g *statPipeGate) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// note records one clean pipelined batch: first is the time to its first
// reply, last to its last. The batch was answered together when the other
// replies followed within half the first one's time.
func (g *statPipeGate) note(first, last time.Duration) {
	if first <= 0 || last < first {
		return
	}
	g.mu.Lock()
	g.samples[g.next] = statPipeSample{at: g.clock(), together: 2*(last-first) <= first}
	g.next = (g.next + 1) % len(g.samples)
	g.mu.Unlock()
}

// together reports whether every recent sample was answered together.
func (g *statPipeGate) together() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	since := g.clock().Add(-statPipeWindow)
	for _, s := range g.samples {
		if !s.together || !s.at.After(since) {
			return false
		}
	}
	return true
}

// poolPass is the ids one StatStream pass assigned to one provider.
type poolPass struct {
	p   *pool
	ids []string
	// claimed collects 223s from a STAT-untrusted provider, verified with a
	// BODY header check after the pass.
	claimed map[string]bool
}

// statWork is one batch handed to a worker.
type statWork struct {
	ids     []string
	started time.Time
	hedge   bool          // a re-send of one of a straggler's unanswered ids
	waited  time.Duration // (re-send) how long the straggler had been out
	since   time.Time     // (re-send) when the straggler was sent
	// (straggler) resent is how many of its ids were looked at for a
	// re-send; hedged is set once all were.
	resent int
	hedged bool
}

// statRun is one provider's share of a StatStream pass. Only the pass's
// collector goroutine touches it.
type statRun struct {
	ps      *poolPass
	pull    int  // ids per batch
	hedging bool // viewer-facing: re-send stragglers
	queue   []string
	// copies counts batches holding an id that are out with a worker.
	copies    map[string]int
	queued    map[string]bool
	answered  map[string]bool
	errored   map[string]bool // a non-lockout error, not (yet) answered
	settled   map[string]bool
	unsettled int
	inflight  []*statWork
	last      time.Time       // last answer, or the pass start
	lats      []time.Duration // answered batch times
	parked    []chan *statWork
	senders   map[int]bool // workers that sent a batch
	// retry holds re-sends that found no idle connection, tried again from
	// retryAt.
	retry   []statRetry
	retryAt time.Time
}

type statRetry struct {
	id    string
	since time.Time // when the straggler holding id was sent
}

func newStatRun(ps *poolPass, pull int, hedging bool, now time.Time) *statRun {
	r := &statRun{
		ps: ps, pull: max(1, pull), hedging: hedging,
		queue:    slices.Clone(ps.ids),
		copies:   make(map[string]int, len(ps.ids)),
		queued:   make(map[string]bool, len(ps.ids)),
		answered: make(map[string]bool, len(ps.ids)),
		errored:  make(map[string]bool),
		settled:  make(map[string]bool, len(ps.ids)),
		last:     now,
		senders:  make(map[int]bool),
	}
	for _, id := range ps.ids {
		r.queued[id] = true
	}
	r.unsettled = len(ps.ids)
	return r
}

// hedgeDelay is how long answers must stop before a straggler is re-sent:
// three median batch times, clamped.
func (r *statRun) hedgeDelay() time.Duration {
	if len(r.lats) == 0 {
		return statHedgeMax
	}
	s := slices.Clone(r.lats)
	slices.Sort(s)
	return min(max(3*s[len(s)/2], statHedgeMin), statHedgeMax)
}

// next hands out the next batch: queued ids first, then (viewer-facing) a
// re-send of the oldest straggler once answers have stopped for the hedge
// delay. It returns nil when there is nothing to do right now.
func (r *statRun) next(now time.Time) *statWork {
	if len(r.queue) > 0 {
		n := min(r.pull, len(r.queue))
		w := &statWork{ids: slices.Clone(r.queue[:n]), started: now}
		r.queue = r.queue[n:]
		for _, id := range w.ids {
			delete(r.queued, id)
			r.copies[id]++
		}
		r.inflight = append(r.inflight, w)
		return w
	}
	for len(r.retry) > 0 && !now.Before(r.retryAt) {
		rt := r.retry[0]
		r.retry = r.retry[1:]
		if r.answered[rt.id] || r.settled[rt.id] {
			continue
		}
		w := &statWork{ids: []string{rt.id}, started: now, hedge: true, since: rt.since, waited: now.Sub(rt.since)}
		r.copies[rt.id]++
		r.inflight = append(r.inflight, w)
		return w
	}
	for {
		s, ok := r.straggler(now)
		if !ok {
			return nil
		}
		// One id per re-send, each on its own idle connection: a server
		// stuck on one article holds up only that article's copy, not the
		// ids pipelined behind it.
		for s.resent < len(s.ids) {
			id := s.ids[s.resent]
			s.resent++
			if r.answered[id] || r.settled[id] {
				continue
			}
			if s.resent == len(s.ids) {
				s.hedged = true
			}
			w := &statWork{ids: []string{id}, started: now, hedge: true, waited: now.Sub(s.started), since: s.started}
			r.copies[id]++
			r.inflight = append(r.inflight, w)
			return w
		}
		s.hedged = true
	}
}

// straggler returns the oldest batch that may be re-sent now.
func (r *statRun) straggler(now time.Time) (*statWork, bool) {
	at, w := r.hedgeAt()
	if w == nil || now.Before(at) {
		return nil, false
	}
	return w, true
}

// wakeAt is when an idle worker could next be given a re-send (zero when
// none is due).
func (r *statRun) wakeAt() time.Time {
	at, w := r.hedgeAt()
	if w == nil {
		at = time.Time{}
	}
	if len(r.retry) > 0 && (at.IsZero() || r.retryAt.Before(at)) {
		at = r.retryAt
	}
	return at
}

// noRoom records that the re-send w found no idle connection.
func (r *statRun) noRoom(w *statWork, now time.Time) {
	for _, id := range w.ids {
		if !r.answered[id] && !r.settled[id] {
			r.retry = append(r.retry, statRetry{id: id, since: w.since})
		}
	}
	r.retryAt = now.Add(statHedgeRetry)
}

// hedgeAt is when the oldest batch not yet re-sent becomes a straggler.
func (r *statRun) hedgeAt() (time.Time, *statWork) {
	if !r.hedging || r.unsettled == 0 {
		return time.Time{}, nil
	}
	for _, w := range r.inflight {
		if w.hedge || w.hedged {
			continue
		}
		since := w.started
		if r.last.After(since) {
			since = r.last
		}
		return since.Add(r.hedgeDelay()), w
	}
	return time.Time{}, nil
}

// settle marks id settled when it was answered, or when no copy of it is
// left to answer. It reports whether id settled without an answer after an
// error (the provider could not say).
func (r *statRun) settle(id string) (failed bool) {
	if r.settled[id] {
		return false
	}
	if !r.answered[id] && (r.copies[id] > 0 || r.queued[id]) {
		return false
	}
	r.settled[id] = true
	r.unsettled--
	return !r.answered[id] && r.errored[id]
}

func (r *statRun) finished() bool { return r.unsettled == 0 }

type statReq struct {
	run    *statRun
	worker int
	resp   chan *statWork
}

type statReply struct {
	run      *statRun
	w        *statWork
	worker   int
	values   map[string]bool
	err      error
	borrowed bool // the batch was sent on a borrowed connection
	took     time.Duration
}

// statWorker pulls batches for run until the pass ends or, for a borrowing
// (extra) worker, until a batch cannot start on an idle connection.
func statWorker(ctx context.Context, run *statRun, worker int, extra bool, slotPrio core.Priority, requests chan<- statReq, replies chan<- statReply, done <-chan struct{}) {
	resp := make(chan *statWork, 1)
	p := run.ps.p
	for {
		select {
		case requests <- statReq{run: run, worker: worker, resp: resp}:
		case <-done:
			return
		}
		var w *statWork
		select {
		case w = <-resp:
		case <-done:
			return
		}
		if w == nil {
			return
		}
		borrow := extra || w.hedge
		started := time.Now()
		var values map[string]bool
		var err error
		if borrow && !p.statCanBorrow(slotPrio, extra) {
			err = errStatNoSpare
		} else {
			bctx := ctx
			if borrow {
				bctx = withStatBorrow(ctx)
			}
			values, err = p.statMany(bctx, w.ids)
		}
		select {
		case replies <- statReply{run: run, w: w, worker: worker, values: values, err: err, borrowed: borrow, took: time.Since(started)}:
		case <-done:
			return
		}
		if extra && errors.Is(err, errStatNoSpare) {
			return
		}
	}
}
