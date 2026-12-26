package notify

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/store"
)

// idleQueue runs Service.Run over a fresh database inside a synctest bubble:
// time.Sleep advances the clock Run, its timers and s.opts.Now read.
type idleQueue struct {
	s    *Service
	qs   *store.QueryStats
	sent chan Event

	mu    sync.Mutex
	armed time.Time
	naps  int
}

func startIdleQueue(t *testing.T, channels ...Channel) *idleQueue {
	t.Helper()
	ctx := context.Background()
	db := store.OpenTest(t)
	h := &idleQueue{s: New(db, Options{}), sent: make(chan Event, 16)}
	const owner = "test.idle"
	kind := ChannelKind{
		ID: extend.PluginID(owner, "sink"), Owner: owner, Label: extend.PluginText(owner, "name"), Selectable: true,
		Validate: func(Channel) error { return nil },
		Deliver: func(_ context.Context, _ *Service, _ Channel, e Event) error {
			h.sent <- e
			return nil
		},
	}
	if err := h.s.RegisterChannelKind(kind); err != nil {
		t.Fatal(err)
	}
	for _, c := range channels {
		c.Kind = kind.ID
		if err := h.s.Save(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	h.s.idleHook = func(next time.Time) {
		h.mu.Lock()
		h.armed, h.naps = next, h.naps+1
		h.mu.Unlock()
	}
	runCtx, qs := store.WithQueryStats(ctx)
	h.qs = qs
	runCtx, cancel := context.WithCancel(runCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.s.Run(runCtx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	synctest.Wait()
	return h
}

func (h *idleQueue) sleeping() (time.Time, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.armed, h.naps
}

func (h *idleQueue) delivered(t *testing.T) []Event {
	t.Helper()
	var out []Event
	for {
		select {
		case e := <-h.sent:
			out = append(out, e)
		default:
			return out
		}
	}
}

// Beta 8 opened a write transaction per enabled channel every second with
// nothing queued. An enabled channel and an empty queue now cost nothing.
func TestIdleDeliveryOpensNoWriteTransactions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := startIdleQueue(t, Channel{ID: "a", Enabled: true, Events: []string{"*"}}, Channel{ID: "b", Enabled: true, Events: []string{"*"}, DigestMinutes: 5})
		if n := h.qs.WriteTransactions(); n != 0 {
			t.Fatalf("the first pass over an empty queue opened %d write transactions", n)
		}
		queries := h.qs.Queries()
		armed, naps := h.sleeping()
		if !armed.IsZero() {
			t.Fatalf("the idle queue armed %v, want no timer", armed)
		}

		time.Sleep(time.Hour)
		synctest.Wait()

		if n := h.qs.WriteTransactions(); n != 0 {
			t.Errorf("an hour idle opened %d write transactions, want 0", n)
		}
		if n := h.qs.Queries() - queries; n != 0 {
			t.Errorf("an hour idle ran %d queries, want 0", n)
		}
		if _, after := h.sleeping(); after != naps {
			t.Errorf("the idle queue woke %d times in an hour, want 0", after-naps)
		}
	})
}

// A queued notification wakes delivery at once; a digest goes out when its
// window closes and a full rate window reopens at its stored time, never
// earlier; then the queue is idle again.
func TestDeliveryWakesOnEnqueueAndHonoursDueTimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := startIdleQueue(t,
			Channel{ID: "now", Enabled: true, Events: []string{"test"}, PerMinute: 1},
			Channel{ID: "digest", Enabled: true, Events: []string{"title.available"}, DigestMinutes: 10},
		)

		start := time.Now()
		if err := h.s.Emit(ctx, Event{Kind: "test", Title: "first"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := h.delivered(t); len(got) != 1 || got[0].Title != "first" || !time.Now().Equal(start) {
			t.Fatalf("after the enqueue delivered %+v after %v, want the event at once", got, time.Since(start))
		}

		// The channel's one-per-minute window is full: the second event
		// waits for it to reopen.
		if err := h.s.Emit(ctx, Event{Kind: "test", Title: "second"}); err != nil {
			t.Fatal(err)
		}
		if err := h.s.Emit(ctx, Event{Kind: "title.available", Title: "digested"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := h.delivered(t); len(got) != 0 {
			t.Fatalf("delivered %+v inside the rate window and before the digest window closed", got)
		}
		if armed, _ := h.sleeping(); !armed.Equal(start.Add(deliveryBudgetWindow).Truncate(time.Second)) {
			t.Fatalf("armed %v, want the rate window's end %v", armed, start.Add(deliveryBudgetWindow))
		}
		time.Sleep(deliveryBudgetWindow - time.Second)
		synctest.Wait()
		if got := h.delivered(t); len(got) != 0 {
			t.Fatalf("delivered %+v before the rate window reopened", got)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := h.delivered(t); len(got) != 1 || got[0].Title != "second" {
			t.Fatalf("when the rate window reopened delivered %+v, want the second event", got)
		}

		if armed, _ := h.sleeping(); !armed.Equal(start.Add(10 * time.Minute).Truncate(time.Second)) {
			t.Fatalf("armed %v, want the digest window's end %v", armed, start.Add(10*time.Minute))
		}
		txs := h.qs.WriteTransactions()
		time.Sleep(time.Until(start.Add(10*time.Minute)) - time.Second)
		synctest.Wait()
		if got := h.delivered(t); len(got) != 0 {
			t.Fatalf("delivered %+v before the digest window closed", got)
		}
		if n := h.qs.WriteTransactions() - txs; n != 0 {
			t.Errorf("waiting for the digest opened %d write transactions", n)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := h.delivered(t); len(got) != 1 || got[0].Title != "digested" {
			t.Fatalf("when the digest window closed delivered %+v, want the digested event", got)
		}

		if armed, _ := h.sleeping(); !armed.IsZero() {
			t.Fatalf("with the queue empty armed %v, want no timer", armed)
		}
		txs, queries := h.qs.WriteTransactions(), h.qs.Queries()
		time.Sleep(time.Hour)
		synctest.Wait()
		if n := h.qs.WriteTransactions() - txs; n != 0 {
			t.Errorf("an hour idle after delivering opened %d write transactions", n)
		}
		if n := h.qs.Queries() - queries; n != 0 {
			t.Errorf("an hour idle after delivering ran %d queries", n)
		}
	})
}

// Another node queues the row: the bus wake reaches this node's loop.
func TestDeliveryWakesOnBusMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bus := &localBus{subs: map[string][]func([]byte){}}
		ctx := context.Background()
		db := store.OpenTest(t)
		sent := make(chan Event, 4)
		const owner = "test.idle"
		kind := ChannelKind{ID: extend.PluginID(owner, "sink"), Owner: owner, Label: extend.PluginText(owner, "name"), Selectable: true,
			Validate: func(Channel) error { return nil },
			Deliver:  func(_ context.Context, _ *Service, _ Channel, e Event) error { sent <- e; return nil }}
		leader, other := New(db, Options{Bus: bus}), New(db, Options{Bus: bus})
		for _, s := range []*Service{leader, other} {
			if err := s.RegisterChannelKind(kind); err != nil {
				t.Fatal(err)
			}
		}
		if err := other.Save(ctx, Channel{ID: "a", Kind: kind.ID, Enabled: true, Events: []string{"test"}}); err != nil {
			t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); leader.Run(runCtx) }()
		defer func() { cancel(); <-done }()
		synctest.Wait()

		start := time.Now()
		if err := other.Emit(ctx, Event{Kind: "test", Title: "from another node"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case e := <-sent:
			if e.Title != "from another node" || !time.Now().Equal(start) {
				t.Fatalf("delivered %+v after %v", e, time.Since(start))
			}
		default:
			t.Fatal("the bus wake did not reach the delivering node")
		}
	})
}

type localBus struct {
	mu   sync.Mutex
	subs map[string][]func([]byte)
}

func (b *localBus) Publish(_ context.Context, topic string, payload []byte) error {
	b.mu.Lock()
	fns := append([]func([]byte){}, b.subs[topic]...)
	b.mu.Unlock()
	for _, fn := range fns {
		fn(payload)
	}
	return nil
}

func (b *localBus) Subscribe(topic string, fn func([]byte)) func() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.subs[topic] = append(b.subs[topic], fn)
	i := len(b.subs[topic]) - 1
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.subs[topic][i] = func([]byte) {}
	}
}
