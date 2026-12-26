package debrid

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type keepRead struct {
	at   time.Time
	path string
}

type keepReadWindow struct {
	active   bool
	ordinary int
	until    time.Time
	requests []keepRead
}

func (p *accountPacer) separateKeepReads() bool {
	return p.kind == "torbox" || p.kind == "offcloud"
}

// TorBox and Offcloud ordinarily have no local minute window. Count
// ordinary requests in flight only so Keep yields between page reads.
func (p *accountPacer) enterRead(ctx context.Context, path string) (func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := &p.reads
	if !core.KeepWork(ctx) {
		w.ordinary++
		return func() { p.mu.Lock(); w.ordinary--; p.mu.Unlock() }, nil
	}
	if err := p.reserveRead(ctx, path, false); err != nil {
		return nil, err
	}
	w.active = true
	return func() { p.mu.Lock(); w.active = false; p.mu.Unlock() }, nil
}

// Called under p.mu. A transport replay occupies the same in-flight
// slot but must earn a fresh departure.
func (p *accountPacer) reserveRead(ctx context.Context, path string, replay bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w := &p.reads
	now := p.clock()
	if now.Before(w.until) {
		return &core.SourceCooldownError{Account: p.kind, Until: w.until, Cause: ErrRateLimited}
	}
	if w.ordinary > 0 || w.active && !replay {
		return core.ErrWaitingForSlot
	}
	for len(w.requests) > 0 && !now.Before(w.requests[0].at.Add(time.Minute)) {
		w.requests = w.requests[1:]
	}
	var next time.Time
	if len(w.requests) >= 125 {
		next = w.requests[0].at.Add(time.Minute)
	}
	if p.kind == "torbox" {
		count := 0
		var first time.Time
		for _, r := range w.requests {
			if r.path == path {
				if count == 0 {
					first = r.at
				}
				count++
			}
		}
		if count >= 80 {
			next = first.Add(time.Minute)
		}
	}
	if !next.IsZero() {
		return &core.SourceCooldownError{Account: p.kind, Until: next, Cause: core.ErrWaitingForSlot}
	}
	w.requests = append(w.requests, keepRead{now, path})
	return nil
}

func (p *accountPacer) pauseRead(ctx context.Context, delay time.Duration) time.Time {
	if !p.separateKeepReads() || !core.KeepWork(ctx) {
		p.pauseRefusal(delay)
		return p.retryAt()
	}
	if delay <= 0 {
		delay = time.Minute
		if p.kind == "torbox" {
			delay += time.Second
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	until := p.clock().Add(delay)
	if until.After(p.reads.until) {
		p.reads.until = until
	}
	return p.reads.until
}
