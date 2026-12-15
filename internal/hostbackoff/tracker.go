// Package hostbackoff tracks bounded per-host retry pauses.
package hostbackoff

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/lru"
)

type entry struct {
	until time.Time
	shift int
	stamp uint64
}

// Tracker keeps the most recently used host pauses and their retry histories.
type Tracker struct {
	mu       sync.Mutex
	hosts    *lru.Cache[string, entry]
	stamp    uint64
	initial  time.Duration
	ceiling  time.Duration
	maxShift int
}

func New(capacity int, initial, ceiling time.Duration, maxShift int) *Tracker {
	return &Tracker{
		hosts:    lru.New(lru.Options[string, entry]{MaxEntries: capacity}),
		initial:  initial,
		ceiling:  ceiling,
		maxShift: maxShift,
	}
}

// Admit returns a request stamp and the active pause, if any, from the same
// snapshot. A zero deadline means the request can proceed.
func (t *Tracker) Admit(host string, now time.Time) (uint64, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if prev, ok := t.hosts.Peek(host); ok && now.Before(prev.until) {
		t.hosts.Get(host)
		return t.stamp, prev.until
	}
	return t.stamp, time.Time{}
}

// Wait admits a request after its host pause expires, rechecking after each
// wake in case another response extended the pause.
func (t *Tracker) Wait(ctx context.Context, host string) (uint64, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		now := time.Now()
		stamp, until := t.Admit(host, now)
		if until.IsZero() {
			return stamp, ctx.Err()
		}
		timer := time.NewTimer(time.Until(until))
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, ctx.Err()
		case <-timer.C:
		}
	}
}

// Pause records a retry delay. A nonpositive delay uses the caller's
// exponential fallback. Existing pauses can only be extended.
func (t *Tracker) Pause(host string, now time.Time, delay time.Duration) time.Time {
	if host == "" {
		if delay > 0 {
			return now.Add(delay)
		}
		return time.Time{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	prev, found := t.hosts.Peek(host)
	shift := 0
	if found {
		shift = min(prev.shift+1, t.maxShift)
	}
	if delay <= 0 {
		delay = min(t.initial<<shift, t.ceiling)
	}
	until := now.Add(delay)
	if prev.until.After(until) {
		until = prev.until
	}
	t.stamp++
	t.hosts.Add(host, entry{until: until, shift: shift, stamp: t.stamp})
	return until
}

// Success clears retry history only if no pause was recorded since admission.
func (t *Tracker) Success(host string, stamp uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if prev, ok := t.hosts.Peek(host); ok && prev.stamp <= stamp {
		t.hosts.Remove(host)
	}
}
