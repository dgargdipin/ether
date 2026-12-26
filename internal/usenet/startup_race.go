package usenet

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/yenc"
)

const (
	// startupRaceAfter is how many providers must have refused the article,
	// in this pass or remembered from a recent one, to start the race.
	startupRaceAfter = 1
	// Bound the wait for a provider to start a BODY. Bodies already underway
	// keep the pool's normal command and idle deadlines.
	startupRaceTimeout = 3 * time.Second
)

// startupRaceWanted reports whether a pass for this read may race: only the
// opening BODY reads of a copy carry the marker, and metered, cache-fill or
// background reads never race.
func startupRaceWanted(ctx context.Context, kind string) bool {
	return kind == "fetch-body" && core.IsStartupArticle(ctx) && !core.MeteredUsenetBody(ctx)
}

type raceMiss struct {
	p   *pool
	err error
}

// raceOutcome is what the asked providers answered to BODY. Only their own
// "no such article" is a miss. Errors and silence remain undecided for the
// ordinary loop.
type raceOutcome struct {
	asked   int
	missing []raceMiss
	present int   // started sending
	winner  *pool // delivered part
	part    *yenc.Part
}

type raceAnswer struct {
	p       *pool
	part    *yenc.Part
	started bool
	err     error
}

// startupBodyRace asks unmetered providers with spare capacity for an
// opening BODY. The first complete, validated article wins. A skipped
// provider remains for the normal loop.
func (f *Fetcher) startupBodyRace(ctx context.Context, id string, groups []string, prio core.Priority, rest []*pool, known []string, live *hedgeRace) (out raceOutcome) {
	var admitted []*pool
	for _, p := range rest {
		if p.cfg.Backfill || p.cfg.Metered || slices.Contains(known, p.key) ||
			p.brk.allow() != nil || p.spare(prio, time.Time{}) <= 0 || ctx.Err() != nil ||
			!p.sem.TryAcquire(prio) {
			continue
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			p.sem.Release(prio)
			continue
		}
		p.bodyWG.Add(1)
		p.mu.Unlock()
		admitted = append(admitted, p)
	}
	if len(admitted) < 2 || !live.beginRefusalRace() {
		for _, p := range admitted {
			p.sem.Release(prio)
			p.bodyWG.Done()
		}
		return out
	}
	out.asked = len(admitted)
	started := time.Now()
	base, cancelAll := context.WithCancel(context.WithoutCancel(ctx))
	stopCaller := context.AfterFunc(ctx, cancelAll)
	defer stopCaller()

	var mu sync.Mutex
	var lead *pool
	var report func(int)
	if progress := core.SourceProgressFrom(ctx); progress != nil && progress.Received != nil {
		advanced := 0
		report = func(total int) {
			mu.Lock()
			defer mu.Unlock()
			// Advance by the furthest read of this article. Several
			// providers may be reporting the same bytes.
			if total > advanced && base.Err() == nil {
				progress.Received(total - advanced)
				advanced = total
			}
		}
	}
	type attempt struct {
		cancel  context.CancelFunc
		started bool
	}
	attempts := make([]*attempt, 0, out.asked)
	answers := make(chan raceAnswer, out.asked)
	var wg sync.WaitGroup
	for _, p := range admitted {
		rctx, cancel := context.WithCancel(base)
		state := &attempt{cancel: cancel}
		attempts = append(attempts, state)
		wg.Go(func() {
			defer p.bodyWG.Done()
			defer cancel()
			stopPool := context.AfterFunc(p.ctx, cancel)
			defer stopPool()
			a := raceAnswer{p: p}
			begin := func() bool {
				a.started = true
				mu.Lock()
				defer mu.Unlock()
				state.started = true
				if lead == nil {
					lead = p
				}
				return lead == p
			}
			a.part, a.err = f.raceBody(rctx, p, id, groups, prio, begin, report)
			answers <- a
		})
	}
	timeout := time.AfterFunc(startupRaceTimeout, func() {
		mu.Lock()
		defer mu.Unlock()
		for _, state := range attempts {
			if !state.started {
				state.cancel()
			}
		}
	})
	go func() {
		wg.Wait()
		timeout.Stop()
		cancelAll()
	}()

	note := func(a raceAnswer) {
		var reply *ProtocolError
		if errors.Is(a.err, ErrNoSuchArticle) && errors.As(a.err, &reply) && reply.Cmd == "BODY" {
			out.missing = append(out.missing, raceMiss{a.p, a.err})
		} else if a.started {
			out.present++
		}
	}
	for range out.asked {
		select {
		case <-ctx.Done():
			// Keep refusals that were already delivered to the race, without
			// waiting for unanswered providers to unwind.
			cancelAll()
			for {
				select {
				case a := <-answers:
					note(a)
				default:
					return out
				}
			}
		case a := <-answers:
			note(a)
			if a.err == nil {
				out.winner, out.part = a.p, a.part
				mu.Lock()
				cancelAll()
				mu.Unlock()
			}
		}
		if out.winner != nil {
			break
		}
	}
	if debuggate.Enabled(ctx, f.log) {
		f.log.Debug("usenet: startup body race",
			"asked", out.asked,
			"missing", len(out.missing),
			"undecided", out.asked-len(out.missing)-out.present,
			"served", out.winner != nil,
			"duration", time.Since(started),
		)
	}
	return out
}

// startupConn owns a reserved slot. A cold attempt uses the pool's
// speculative dial path, which never queues for a socket or handshake slot.
func (p *pool) startupConn(ctx context.Context, prio core.Priority, preferFresh bool) (*Conn, error) {
	if err := ctx.Err(); err != nil {
		p.sem.Release(prio)
		return nil, err
	}
	if err := p.brk.idleAllowed(); err != nil {
		p.sem.Release(prio)
		return nil, err
	}
	var c *Conn
	var err error
	if !preferFresh {
		c, err = p.takeIdle()
	}
	if err == nil && c == nil {
		// Like a hedge, speculative startup work leaves recovery probes to
		// demand work and never changes the learned cap on a transient limit.
		probe, admitErr := p.brk.admit()
		if probe != 0 {
			p.brk.releaseProbe(probe)
			admitErr = ErrProviderBackoff
		}
		if admitErr == nil {
			p.mu.Lock()
			p.limit.hedgeReserved++
			p.mu.Unlock()
			c, err = p.dialHedge(ctx)
		} else {
			err = admitErr
		}
	}
	if err != nil {
		p.sem.Release(prio)
		return nil, err
	}
	return c, nil
}

func (f *Fetcher) raceBody(ctx context.Context, p *pool, id string, groups []string, prio core.Priority, begin func() bool, report func(int)) (*yenc.Part, error) {
	start := time.Now()
	var part *yenc.Part
	var refusal error
	var wire int64
	first, bodyStarted, retry := true, false, false
	err := p.withConnAttempts(ctx, prio, 2, true, func(preferFresh bool) (*Conn, error) {
		if !first && (!retry || p.spare(prio, time.Time{}) <= 0 || !p.sem.TryAcquire(prio)) {
			return nil, errHedgeDialSkipped
		}
		first = false
		return p.startupConn(ctx, prio, preferFresh)
	}, func(ctx context.Context, c *Conn) error {
		c.bodyStarted = false
		if p.o.UseGroup && len(groups) > 0 && !slices.Contains(groups, c.CurrentGroup()) {
			if err := c.Group(ctx, groups[0]); err != nil && !errors.Is(err, ErrNoSuchGroup) {
				return err
			}
		}
		before := c.wireBytes()
		defer func() { wire += c.wireBytes() - before }()
		br, err := c.body(ctx, id, func() bool { return ctx.Err() != nil }, p.canDrainBody)
		if err != nil {
			if errors.Is(err, ErrNoSuchArticle) {
				refusal = err
			}
			return err
		}
		bodyStarted = true
		retry = begin() // only the leading pool can retry a broken socket
		if report != nil {
			total := c.r.Buffered()
			c.wireConn.onRead = func(n int) {
				total += n
				report(total)
			}
			defer func() { c.wireConn.onRead = nil }()
			report(total)
		}
		limit := articleDecodeLimit(ctx)
		part, err = c.decodeOpen(ctx, id, br, &yenc.DecodeOptions{MaxSize: articleDecodeSize(p.o.MaxArticleSize, limit)})
		return articleDecodeError(err, p.o.MaxArticleSize, limit)
	})
	// Cancellation can supersede a command's error in the pool, but a
	// parsed BODY refusal is still evidence about this provider.
	if refusal != nil {
		err = refusal
	}
	p.statTrust.noteBodyResult(id, err, bodyStarted, ctx)
	switch {
	case err == nil:
		p.brk.success()
		p.articles.Add(1)
		err = validateArticleSlot(ctx, part)
	case errors.Is(err, ErrNoSuchArticle):
		p.bodyMisses.Add(1)
		var pe *ProtocolError
		if errors.As(err, &pe) && pe.Code == 451 {
			p.bodyTakedowns.Add(1)
		}
	}
	if debuggate.Enabled(ctx, f.log) {
		f.logBodyFetch(p, prio, part, "wire_bytes", wire, time.Since(start), 0, false, err)
	}
	if err != nil {
		return nil, err
	}
	return part, nil
}
