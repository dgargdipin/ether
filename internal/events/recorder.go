package events

import (
	"sync"
	"time"
)

// TestTB is the subset of testing.TB used by test helpers so importing
// internal/events in production binaries never pulls in testing's init flags.
type TestTB interface {
	Helper()
	Fatalf(format string, args ...any)
	Cleanup(func())
}

// Recorder captures events published to a Bus for assertions in tests.
type Recorder struct {
	sub    *Subscription
	mu     sync.Mutex
	events []Envelope
	notify chan struct{}
	done   chan struct{}
}

// NewTestBus constructs a Bus wired to a Recorder subscribed to all events
// (including dry-run events) and automatically cleans up when t finishes.
func NewTestBus(t TestTB, opts ...BusOptions) (*Bus, *Recorder) {
	t.Helper()
	var o BusOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.NodeID == "" {
		o.NodeID = "test-node"
	}
	if o.DefaultBuffer <= 0 {
		o.DefaultBuffer = 1024
	}
	bus := NewBus(o)
	rec := NewRecorder(bus, "*")
	t.Cleanup(func() {
		rec.Close()
		bus.Close()
	})
	return bus, rec
}

// NewRecorder attaches a capturing subscriber to bus for patterns (default "*").
func NewRecorder(bus *Bus, patterns ...string) *Recorder {
	if len(patterns) == 0 {
		patterns = []string{"*"}
	}
	sub := bus.Subscribe(SubscriptionOptions{
		Name:          "test-recorder",
		Buffer:        1024,
		Patterns:      patterns,
		IncludeDryRun: true,
	})
	r := &Recorder{
		sub:    sub,
		notify: make(chan struct{}),
		done:   make(chan struct{}),
	}
	go func() {
		defer close(r.done)
		for ev := range sub.C() {
			r.mu.Lock()
			r.events = append(r.events, ev)
			close(r.notify)
			r.notify = make(chan struct{})
			r.mu.Unlock()
		}
	}()
	return r
}

// Close unsubscribes and waits for the recorder goroutine to exit.
func (r *Recorder) Close() {
	if r == nil {
		return
	}
	r.sub.Unsubscribe()
	<-r.done
}

// Reset clears previously recorded events.
func (r *Recorder) Reset() {
	r.mu.Lock()
	r.events = nil
	r.mu.Unlock()
}

// Events returns a copy of all recorded envelopes in arrival order.
func (r *Recorder) Events() []Envelope {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.events == nil {
		return nil
	}
	out := make([]Envelope, len(r.events))
	for i, ev := range r.events {
		out[i] = ev.clone()
	}
	return out
}

// OfType returns all recorded envelopes matching pattern (exact or prefix).
func (r *Recorder) OfType(pattern string) []Envelope {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Envelope
	for _, ev := range r.events {
		if MatchPattern(pattern, ev.Type) {
			out = append(out, ev.clone())
		}
	}
	return out
}

// WaitFor blocks until an event matching pattern is recorded or timeout expires.
func (r *Recorder) WaitFor(t TestTB, pattern string, timeout time.Duration) Envelope {
	t.Helper()
	return r.WaitForFunc(t, pattern, func(ev Envelope) bool {
		return MatchPattern(pattern, ev.Type)
	}, timeout)
}

// WaitForFunc blocks until pred returns true for a recorded event or timeout expires.
func (r *Recorder) WaitForFunc(t TestTB, desc string, pred func(Envelope) bool, timeout time.Duration) Envelope {
	t.Helper()
	ev, found, count := r.waitFor(pred, timeout)
	if !found {
		t.Fatalf("events: timed out after %s waiting for %s (recorded %d events)", timeout, desc, count)
	}
	return ev
}

// AssertNone fails t if any event matching pattern is recorded within wait.
func (r *Recorder) AssertNone(t TestTB, pattern string, wait time.Duration) {
	t.Helper()
	ev, found, _ := r.waitFor(func(ev Envelope) bool {
		return MatchPattern(pattern, ev.Type)
	}, wait)
	if found {
		t.Fatalf("events: expected no %q events, got %+v", pattern, ev)
	}
}

func (r *Recorder) waitFor(pred func(Envelope) bool, timeout time.Duration) (event Envelope, found bool, count int) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	timedOut := false
	for {
		r.mu.Lock()
		// Existing entries are immutable. Appending or resetting the recorder
		// leaves this snapshot safe to scan without holding the lock.
		events, notify := r.events, r.notify
		r.mu.Unlock()
		for _, ev := range events {
			if pred(ev.clone()) {
				return ev.clone(), true, len(events)
			}
		}
		if timedOut {
			return Envelope{}, false, len(events)
		}
		select {
		case <-notify:
		case <-deadline.C:
			// A recording and the timer can both be ready. Scan again before
			// reporting a timeout.
			timedOut = true
		}
	}
}
