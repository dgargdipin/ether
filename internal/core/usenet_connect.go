package core

import (
	"context"
	"sync"
	"time"
)

type usenetConnectKey struct{}

type usenetConnect struct {
	mu      sync.Mutex
	active  int
	since   time.Time
	waited  time.Duration
	changed chan struct{}
}

// WithUsenetConnectWait scopes NNTP connection-setup waits so health-check
// deadlines measure release inspection (STAT/BODY) rather than TCP, TLS,
// greeting, and AUTHINFO handshakes. If ctx already carries a tracker, it is
// preserved.
//
// The tracker is deliberately one union clock per Resolve context, not one
// per candidate: "connection setup" also covers cold-pool semaphore waits
// while no connection is established yet, so candidate A's dials pause
// candidate B's health deadline even while B is slowly STAT-ing on a warm
// socket, and health-check elapsed logs include those sibling pauses. That
// stays bounded because every dial keeps its own DialTimeout and the parent
// attempt context still bounds the whole check.
func WithUsenetConnectWait(ctx context.Context) context.Context {
	if ctx.Value(usenetConnectKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, usenetConnectKey{}, &usenetConnect{changed: make(chan struct{})})
}

// UsenetConnectWaitTime reports cumulative NNTP connection-setup time observed
// on ctx and whether a connection handshake is currently in progress.
func UsenetConnectWaitTime(ctx context.Context) (time.Duration, bool) {
	if wait, _ := ctx.Value(usenetConnectKey{}).(*usenetConnect); wait != nil {
		return wait.snapshot()
	}
	return 0, false
}

// BeginUsenetConnect excludes an in-progress NNTP connection handshake (or cold
// pool wait while zero connections are established) from Usenet health-check
// budgets. Parent cancellation and explicit dial timeouts still apply.
func BeginUsenetConnect(ctx context.Context) func() {
	wait, _ := ctx.Value(usenetConnectKey{}).(*usenetConnect)
	if wait == nil || ctx.Err() != nil {
		return func() {}
	}
	wait.mu.Lock()
	if ctx.Err() != nil {
		wait.mu.Unlock()
		return func() {}
	}
	if wait.active == 0 {
		wait.since = time.Now()
	}
	wait.active++
	close(wait.changed)
	wait.changed = make(chan struct{})
	wait.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			wait.mu.Lock()
			wait.active--
			if wait.active == 0 {
				wait.waited += time.Since(wait.since)
			}
			close(wait.changed)
			wait.changed = make(chan struct{})
			wait.mu.Unlock()
		})
	}
}

func (w *usenetConnect) snapshot() (time.Duration, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.elapsedLocked(), w.active > 0
}

func (w *usenetConnect) elapsedLocked() time.Duration {
	elapsed := w.waited
	if w.active > 0 {
		elapsed += time.Since(w.since)
	}
	return elapsed
}

type usenetHealthDeadline struct {
	context.Context
	wait     *usenetConnect
	parent   context.Context
	deadline time.Time
	initial  time.Duration
}

func (d usenetHealthDeadline) Deadline() (time.Time, bool) {
	waited, active := d.wait.snapshot()
	if active {
		return d.parent.Deadline()
	}
	end := d.deadline.Add(waited - d.initial)
	if parent, ok := d.parent.Deadline(); ok && parent.Before(end) {
		end = parent
	}
	return end, true
}

// WithUsenetHealthTimeout bounds Usenet release health inspection to budget
// while excluding NNTP connection-setup time marked by BeginUsenetConnect.
func WithUsenetHealthTimeout(parent context.Context, budget time.Duration, cause error) (context.Context, context.CancelFunc) {
	ctx, cancel := withUsenetHealthDeadline(parent, time.Now().Add(budget), cause)
	return ctx, func() { cancel(nil) }
}

// WithUsenetHealthDeadline bounds Usenet release health inspection to cutoff
// while excluding NNTP connection-setup time marked by BeginUsenetConnect.
func WithUsenetHealthDeadline(parent context.Context, cutoff time.Time) (context.Context, context.CancelFunc) {
	ctx, cancel := withUsenetHealthDeadline(parent, cutoff, nil)
	return ctx, func() { cancel(nil) }
}

func withUsenetHealthDeadline(parent context.Context, cutoff time.Time, cause error) (context.Context, context.CancelCauseFunc) {
	if cause == nil {
		cause = context.DeadlineExceeded
	}
	parentWithWait := WithUsenetConnectWait(parent)
	wait := parentWithWait.Value(usenetConnectKey{}).(*usenetConnect)
	ctx, cancel := newLimitContext(parentWithWait)
	wait.mu.Lock()
	initial := wait.elapsedLocked()
	if wait.active == 0 && !time.Now().Before(cutoff) {
		wait.mu.Unlock()
		cancel(limitReached{cause})
		return usenetHealthDeadline{Context: ctx, parent: parent, wait: wait, deadline: cutoff, initial: initial}, cancel
	}
	wait.mu.Unlock()
	deadline := usenetHealthDeadline{Context: ctx, parent: parent, wait: wait, deadline: cutoff, initial: initial}
	go func() {
		timer := time.NewTimer(time.Hour)
		timer.Stop()
		defer timer.Stop()
		for {
			wait.mu.Lock()
			changed := wait.changed
			var expiry <-chan time.Time
			if wait.active == 0 {
				remaining := time.Until(deadline.deadline.Add(wait.waited - initial))
				if remaining <= 0 {
					cancel(limitReached{cause})
					wait.mu.Unlock()
					return
				}
				timer.Reset(remaining)
				expiry = timer.C
			}
			wait.mu.Unlock()
			select {
			case <-expiry:
			case <-changed:
				timer.Stop()
			case <-ctx.Done():
				return
			}
		}
	}()
	return deadline, cancel
}
