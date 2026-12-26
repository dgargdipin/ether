package transcode

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"sync/atomic"
)

// Decoded-input queues are the elastic part of the raw lookahead budget.
//
// Whatever fixed depths, guarantees and optional charges leave in the budget
// (the pool) is split fairly between the running continuous outputs: each
// output holds one RawShare, and the decoded-input queues of that output
// (RawElastic) may hold its allowance in pictures beyond their free ones.
// The split is max-min fair: an output whose queues cannot hold its even part
// (small pictures, short queues) gets what they hold, and the others split
// the rest evenly. Allowances are worked out on every picture, so a new
// output immediately lowers every other output's allowance: their producers
// stop decoding ahead until playout has taken them below it. One output can
// never keep another at its minimum depth.
//
// The allowances are reserved: optional charges (TryRawLookahead) only get
// what the allowances leave, whether or not the queues are full right now.

var rawShares = struct {
	mu     sync.Mutex
	shares map[*RawShare]struct{}
}{shares: map[*RawShare]struct{}{}}

// rawShareSeconds is one second of raw pictures for every running output, at
// each output's own picture size and frame rate. It raises the budget
// (rawLookaheadLimit) as outputs start and lowers it as they stop.
var rawShareSeconds, rawShareCount atomic.Int64

// RawShare is one continuous output's share of the elastic pool.
type RawShare struct {
	members map[*RawElastic]struct{} // guarded by rawShares.mu
	second  int64                    // one second of this output's pictures

	wakeMu sync.Mutex
	wake   chan struct{} // closed when one of this output's pictures leaves a queue
}

// NewRawShare registers a running continuous output producing format. The
// budget grows by one second of its pictures. Close it when the output stops.
func NewRawShare(format RawFormat) *RawShare {
	s := &RawShare{members: map[*RawElastic]struct{}{}}
	if format.FPSDen > 0 && format.FPSNum > 0 {
		perSecond := int64((format.FPSNum + format.FPSDen - 1) / format.FPSDen)
		s.second = max(0, int64(format.Width)*int64(format.Height)*3/2*perSecond)
	}
	rawShares.mu.Lock()
	rawShares.shares[s] = struct{}{}
	rawShareSeconds.Add(s.second)
	rawShareCount.Add(1)
	rawShares.mu.Unlock()
	rawLookaheadLimit() // log the new limit
	return s
}

// Close removes the output: the remaining outputs split the pool between them.
func (s *RawShare) Close() {
	if s == nil {
		return
	}
	rawShares.mu.Lock()
	if _, running := rawShares.shares[s]; running {
		delete(rawShares.shares, s)
		rawShareSeconds.Add(-s.second)
		rawShareCount.Add(-1)
	}
	rawShares.mu.Unlock()
	rawLookaheadLimit() // log the new limit
	s.notify()
}

// Elastic adds a decoded-picture queue to the output. pictureBytes is one
// picture's full size; free pictures sit outside the budget so the queue can
// always make progress; capacity is the most pictures it can hold; length
// reports how many it holds now.
func (s *RawShare) Elastic(pictureBytes int64, free, capacity int, length func() int) *RawElastic {
	e := &RawElastic{share: s, size: pictureBytes, free: free, capacity: capacity, length: length}
	if s != nil && pictureBytes > 0 {
		rawShares.mu.Lock()
		s.members[e] = struct{}{}
		rawShares.mu.Unlock()
	}
	return e
}

func (s *RawShare) waitChan() <-chan struct{} {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	if s.wake == nil {
		s.wake = make(chan struct{})
	}
	return s.wake
}

func (s *RawShare) notify() {
	s.wakeMu.Lock()
	if s.wake != nil {
		close(s.wake)
		s.wake = nil
	}
	s.wakeMu.Unlock()
}

// RawElastic is one decoded-picture queue drawing on its output's share.
type RawElastic struct {
	share    *RawShare
	size     int64
	free     int
	capacity int
	length   func() int
}

func (e *RawElastic) heldLocked() int64 {
	return int64(max(0, e.length()-e.free)) * e.size
}

// demandLocked is the most the output's queues can hold beyond their free pictures.
func (s *RawShare) demandLocked() int64 {
	var most int64
	for e := range s.members {
		most += int64(max(0, e.capacity-e.free)) * e.size
	}
	return most
}

// rawAllowancesLocked splits the pool max-min fairly between the outputs.
func rawAllowancesLocked() map[*RawShare]int64 {
	pool := max(0, rawLookaheadLimit()-rawLookaheadBytes.Load())
	type claim struct {
		share  *RawShare
		demand int64
	}
	claims := make([]claim, 0, len(rawShares.shares))
	for s := range rawShares.shares {
		claims = append(claims, claim{s, s.demandLocked()})
	}
	slices.SortFunc(claims, func(a, b claim) int { return cmp.Compare(a.demand, b.demand) })
	allowances := make(map[*RawShare]int64, len(claims))
	for i, c := range claims {
		give := min(c.demand, pool/int64(len(claims)-i))
		allowances[c.share] = give
		pool -= give
	}
	return allowances
}

// rawElasticClaim is the part of the budget the outputs' allowances reserve.
func rawElasticClaim() int64 {
	rawShares.mu.Lock()
	defer rawShares.mu.Unlock()
	var claimed int64
	for _, a := range rawAllowancesLocked() {
		claimed += a
	}
	return claimed
}

// fits reports whether the queue may take one more picture now.
func (e *RawElastic) fits() bool {
	if e.length()+1 <= e.free {
		return true
	}
	rawShares.mu.Lock()
	defer rawShares.mu.Unlock()
	if _, running := rawShares.shares[e.share]; !running {
		// The output stopped; its producers are being cancelled.
		return true
	}
	allowance := rawAllowancesLocked()[e.share]
	var held int64
	for m := range e.share.members {
		held += m.heldLocked()
	}
	return held+e.size <= allowance
}

// Acquire returns once the queue may take one more picture. Call it before
// decoding that picture. It waits for this output's playout to take a picture
// (Consumed), never on a clock.
func (e *RawElastic) Acquire(ctx context.Context) error {
	if e == nil || e.share == nil || e.size <= 0 {
		return ctx.Err()
	}
	for {
		// Take the wake channel before checking, so a picture taken
		// between the check and the wait still wakes this producer.
		wake := e.share.waitChan()
		if e.fits() {
			return nil
		}
		select {
		case <-wake:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Consumed reports that a picture left one of this output's queues.
func (e *RawElastic) Consumed() {
	if e != nil && e.share != nil {
		e.share.notify()
	}
}

// Close removes the queue from its output's share.
func (e *RawElastic) Close() {
	if e == nil || e.share == nil {
		return
	}
	rawShares.mu.Lock()
	delete(e.share.members, e)
	rawShares.mu.Unlock()
	e.share.notify()
}
