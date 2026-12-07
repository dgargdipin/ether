package usenet

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func TestParseConnLimit(t *testing.T) {
	for msg, want := range map[string]int{
		"connection limit (50) reached":                       50,
		"Connection limit 8 exceeded":                         8,
		"too many connections (20)":                           20,
		"Max 30 connections per user":                         30,
		"maximum of 12 simultaneous connections reached":      12,
		"connections limit: 40":                               40,
		"account limited to 25 concurrent connections":        25,
		"10 connections allowed":                              10,
		"too many connections":                                0,
		"too many connections from 10.0.0.1":                  0,
		"service temporarily unavailable":                     0,
		"connection limit (0) reached":                        0,
		"you have exceeded the maximum number of connections": 0,
	} {
		if got := parseConnLimit(msg); got != want {
			t.Errorf("parseConnLimit(%q) = %d, want %d", msg, got, want)
		}
	}
}

func TestLimitCeilingHeadroom(t *testing.T) {
	for stated, want := range map[int]int{1: 1, 2: 1, 8: 7, 10: 9, 20: 19, 50: 49, 100: 99} {
		if got := limitCeiling(stated); got != want {
			t.Errorf("limitCeiling(%d) = %d, want %d", stated, got, want)
		}
	}
}

func refusal(text string) error {
	return &ProtocolError{Cmd: "greeting", Code: 502, Msg: text}
}

// refuseAt supplies the peak from a dial wave without opening sockets.
func refuseAt(p *pool, err error, peak int) bool {
	p.mu.Lock()
	p.limit.dialPeak = peak
	generation := p.limit.widenGeneration
	p.mu.Unlock()
	return p.refused(err, generation)
}

// A stated limit caps the pool at N minus headroom; later, lower statements
// lower it further, higher ones never raise it.
func TestStatedLimitCapsAndRatchetsDown(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{MaxConns: 5, RefuseText: "connection limit (5) reached"})
	addSeg(t, s, "a@x", []byte("x"))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 8)}, Options{
		KeepAlive: -1,
		limits:    limitTiming{widen: time.Hour},
	})
	p := poolFor(t, f, "p")
	ctx := t.Context()
	var held []*Conn
	for range 5 {
		c, err := p.get(ctx, core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	err := tryPoolDial(ctx, p)
	for _, c := range held {
		p.put(c, core.PriorityLive)
	}
	if !errors.Is(err, errAtLimit) {
		t.Fatalf("sixth dial = %v, want a capacity refusal", err)
	}
	if got, err := f.Body(ctx, "a@x", nil, core.PriorityLive); err != nil || string(got) != "x" {
		t.Fatalf("BODY = %q, %v", got, err)
	}
	st := p.stats()
	if st.ServerLimit != 5 || st.MaxConnections != 4 || !st.LimitLearned || st.State != StateOK {
		t.Fatalf("stated limit not learned as 5-1: %+v", st)
	}
	if s.Stats().MaxActive != 5 {
		t.Fatal("expected five concurrent connections on the server")
	}

	refuseAt(p, refusal("connection limit (3) reached"), 2)
	if st := statsFor(f, "p"); st.ServerLimit != 3 || st.MaxConnections != 2 {
		t.Fatalf("lower stated limit not applied: %+v", st)
	}
	refuseAt(p, refusal("connection limit (10) reached"), 2)
	if st := statsFor(f, "p"); st.ServerLimit != 3 || st.MaxConnections != 2 {
		t.Fatalf("ceiling rose: %+v", st)
	}
	// Widening an unknown-limit cap never passes the stated ceiling.
	p.mu.Lock()
	p.limit.cap = 1
	p.limit.widenAt = time.Time{}
	widened := p.widenLocked(time.Now())
	capAfter, eff := p.limit.cap, p.effectiveLocked()
	p.mu.Unlock()
	if !widened || capAfter != 0 || eff != 2 {
		t.Fatalf("widen: widened=%v cap=%d effective=%d", widened, capAfter, eff)
	}
}

// Without a stated limit the pool caps at what the server carried and
// widens one connection per interval, only on success.
func TestUnknownLimitWidensOnePerInterval(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 6)}, Options{limits: limitTiming{widen: time.Hour}})
	p := poolFor(t, f, "p")
	if !refuseAt(p, refusal("too many connections"), 2) {
		t.Fatal("refusal with live connections must be retried, not failed")
	}
	if st := statsFor(f, "p"); st.MaxConnections != 2 || !st.LimitLearned || st.ServerLimit != 0 {
		t.Fatalf("not capped at live: %+v", st)
	}
	now := time.Now()
	p.mu.Lock()
	early := p.widenLocked(now)
	p.mu.Unlock()
	if early {
		t.Fatal("widened before the interval passed")
	}
	for want := 3; want <= 6; want++ {
		now = now.Add(2 * time.Hour)
		p.mu.Lock()
		p.widenLocked(now)
		p.mu.Unlock()
		p.applySize()
		if got := statsFor(f, "p").MaxConnections; got != want {
			t.Fatalf("after step: %d connections, want %d", got, want)
		}
	}
	if st := statsFor(f, "p"); st.LimitLearned {
		t.Fatalf("still limited at the configured size: %+v", st)
	}
}

func TestDelayedLimitRefusalUsesWavePeak(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{limits: limitTiming{widen: time.Hour}})
	p := poolFor(t, f, "p")

	// Two sockets held concurrently, then one left the established count
	// while a refusal was already on the wire. The wave still proved two.
	p.mu.Lock()
	p.limit.dialPeak = 2
	generation := p.limit.widenGeneration
	p.mu.Unlock()
	tooMany := refusal("too many connections")
	if !p.refused(tooMany, generation) {
		t.Fatal("capacity refusal was not handled")
	}
	if got := p.stats().MaxConnections; got != 2 {
		t.Fatalf("cap = %d, want the wave peak of 2", got)
	}
	widenTo(t, p)
	if !p.refused(tooMany, generation) {
		t.Fatal("delayed capacity refusal was not handled")
	}
	if got := p.stats().MaxConnections; got != 3 {
		t.Fatalf("old refusal lowered a widened cap to %d, want 3", got)
	}
}

// A cancelled fetch closes its socket; a server still counting that socket
// refuses the immediate redial. That refusal is retried after a short pause
// rather than learned as a limit or counted against the breaker.
func TestTeardownGraceRetriesRefusal(t *testing.T) {
	const grace = time.Second
	run := func(t *testing.T, closeAge time.Duration) (ProviderStats, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		bodyCtx, cancelBody := context.WithCancel(ctx)
		defer cancelBody()
		teardown := make(chan func())
		finishCommand := make(chan struct{})
		s := nntptest.Start(t, nntptest.Options{MaxConns: 1, TeardownGate: teardown})
		addSeg(t, s, "a@x", []byte("alpha"))
		s.SetFault(func(cmd, arg string) nntptest.Fault {
			if cmd == "BODY" && arg == "cancel@x" {
				// Keep the command pending as cancellation reaches the worker.
				// An earlier server EOF could start a stale-socket replay.
				cancelBody()
				select {
				case <-finishCommand:
				case <-ctx.Done():
				}
				return nntptest.Fault{Drop: true}
			}
			return nntptest.Fault{}
		})
		var releaseSlot func()
		var elapsed atomic.Int64
		start := time.Unix(1, 0)
		f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{
			BackoffMin: time.Minute, BackoffMax: time.Minute,
			KeepAlive: -1,
			limits: limitTiming{
				teardownGrace: grace,
				teardownNow:   func() time.Time { return start.Add(time.Duration(elapsed.Load())) },
				refusalPause:  time.Nanosecond,
			},
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				// Keep the old slot held until the server actually refuses a dial.
				if releaseSlot != nil && s.Stats().Rejected == 1 {
					releaseSlot()
					releaseSlot = nil
				}
				var d net.Dialer
				return d.DialContext(ctx, network, addr)
			},
		})
		f.live.policy.off = true
		if _, err := f.Body(ctx, "a@x", nil, core.PriorityLive); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Body(bodyCtx, "cancel@x", nil, core.PriorityLive); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled fetch: %v", err)
		}
		// The waiter can return before the BODY worker discards its socket.
		poolFor(t, f, "p").bodyWG.Wait()
		close(finishCommand)
		select {
		case releaseSlot = <-teardown:
		case <-ctx.Done():
			t.Fatalf("waiting for server to hold the closed slot: %v", ctx.Err())
		}
		elapsed.Store(int64(closeAge))
		_, err := f.Body(ctx, "a@x", nil, core.PriorityLive)
		if got := s.Stats().Rejected; got != 1 {
			t.Fatalf("server refused %d dials, want 1 (redial error: %v)", got, err)
		}
		return statsFor(f, "p"), err
	}
	t.Run("grace", func(t *testing.T) {
		st, err := run(t, grace/2)
		if err != nil {
			t.Fatalf("redial after cancel failed: %v", err)
		}
		if st.TeardownRefusals != 1 || st.LimitRefusals != 0 || st.LimitLearned || st.MaxConnections != 1 || st.State != StateOK || st.Errors != 0 {
			t.Fatalf("teardown refusal treated as a limit: %+v", st)
		}
	})
	t.Run("without grace", func(t *testing.T) {
		st, err := run(t, grace*2)
		if err != nil {
			t.Fatalf("capacity retry without teardown grace failed: %v", err)
		}
		if st.TeardownRefusals != 0 || st.LimitRefusals != 1 || st.Errors != 0 || st.State != StateOK {
			t.Fatalf("expected capacity accounting without provider failure: %+v", st)
		}
	})
}

// Failed handshakes back off exponentially; a successful one resets it.
func TestHandshakeBackoff(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@x", []byte("a"))
	var mu sync.Mutex
	var dials int
	failures := 3
	dialer := func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dials++
		fail := dials <= failures
		mu.Unlock()
		if fail {
			return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("connection reset")}
		}
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{
		DialContext: dialer, FailThreshold: 100, Retries: 5,
		limits: limitTiming{backoffMin: 10 * time.Millisecond, backoffMax: 30 * time.Millisecond},
	})
	if _, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := dials
	mu.Unlock()
	if got != 4 {
		t.Fatalf("%d dials, want 4", got)
	}
	p := poolFor(t, f, "p")
	p.mu.Lock()
	fails, after := p.limit.dialFails, p.limit.dialAfter
	p.mu.Unlock()
	if fails != 0 || !after.IsZero() {
		t.Fatalf("success did not reset backoff: fails=%d after=%v", fails, after)
	}
}

// Each socket Ether closed excuses at most two refusals; after that a
// refusal inside the grace window is a real limit.
func TestTeardownGraceIsBoundedByCloses(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 6)}, Options{limits: limitTiming{widen: time.Hour, teardownGrace: time.Hour}})
	p := poolFor(t, f, "p")
	p.noteClose(1)
	for i := 0; i < 2; i++ {
		if !refuseAt(p, refusal("too many connections"), 3) {
			t.Fatal("excused refusal not retried")
		}
	}
	if st := statsFor(f, "p"); st.TeardownRefusals != 2 || st.LimitRefusals != 0 || st.LimitLearned {
		t.Fatalf("first two refusals not excused: %+v", st)
	}
	refuseAt(p, refusal("too many connections"), 3)
	if st := statsFor(f, "p"); st.TeardownRefusals != 2 || st.LimitRefusals != 1 || st.MaxConnections != 3 {
		t.Fatalf("third refusal should be learned: %+v", st)
	}
}

// widenTo steps p's cap once, as a success after the widen step would.
func widenTo(t *testing.T, p *pool) {
	t.Helper()
	p.mu.Lock()
	moved := p.widenLocked(p.limit.widenAt)
	p.mu.Unlock()
	if !moved {
		t.Fatal("cap did not widen")
	}
	p.applySize()
}

func widenStep(p *pool) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.limit.widenStep
}

// A level the server keeps refusing is probed exponentially less often, up
// to the cap; refusals with no widen in between keep the step.
func TestRefusedWidenBacksOffExponentially(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 8)}, Options{limits: limitTiming{widen: 5 * time.Second, widenMax: 40 * time.Second}})
	p := poolFor(t, f, "p")
	tooMany := refusal("too many connections")
	refuseAt(p, tooMany, 4)
	refuseAt(p, tooMany, 4) // a second dial of the same burst
	if got := widenStep(p); got != 5*time.Second {
		t.Fatalf("first refusals: step %v", got)
	}
	for _, want := range []time.Duration{10, 20, 40, 40} {
		widenTo(t, p)
		if got := statsFor(f, "p").MaxConnections; got != 5 {
			t.Fatalf("widened to %d, want 5", got)
		}
		refuseAt(p, tooMany, 4)
		if got := widenStep(p); got != want*time.Second {
			t.Fatalf("after a refused widen: step %v, want %v", got, want*time.Second)
		}
	}
}

// The backoff resets once a level holds: more established connections than
// the refused level complete a command, or the server refuses only at a
// higher level. A widened level nothing exercised does not reset it.
func TestHeldLevelResetsWidenBackoff(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 8)}, Options{limits: limitTiming{widen: 5 * time.Second, widenMax: time.Minute}})
	p := poolFor(t, f, "p")
	tooMany := refusal("too many connections")
	backedOff := func() {
		t.Helper()
		p.mu.Lock()
		p.limit = connLimit{}
		p.mu.Unlock()
		refuseAt(p, tooMany, 4)
		widenTo(t, p)
		refuseAt(p, tooMany, 4)
		widenTo(t, p)
		refuseAt(p, tooMany, 4)
		widenTo(t, p)
		refuseAt(p, tooMany, 4)
		if got := widenStep(p); got != 40*time.Second {
			t.Fatalf("setup: step %v", got)
		}
	}

	backedOff()
	widenTo(t, p) // cap 5
	p.mu.Lock()
	live := p.live
	p.live = 5 // five established connections, beyond the refused 4
	p.heldLocked()
	p.live = live
	p.mu.Unlock()
	if got := widenStep(p); got != 5*time.Second {
		t.Fatalf("a connection beyond the refused level held: step %v", got)
	}

	backedOff()
	widenTo(t, p) // cap 5
	widenTo(t, p) // a whole step at 5 that no dial exercised
	if got := widenStep(p); got != 40*time.Second {
		t.Fatalf("an unexercised level reset the backoff: step %v", got)
	}

	backedOff()
	widenTo(t, p)
	refuseAt(p, tooMany, 5)
	if got := widenStep(p); got != 5*time.Second {
		t.Fatalf("refused only at a higher level: step %v", got)
	}

	// While dials are in flight, live overstates what is established.
	backedOff()
	widenTo(t, p)
	p.mu.Lock()
	live, dialing := p.live, p.limit.dialing
	p.live, p.limit.dialing = 5, 1
	p.heldLocked()
	p.live, p.limit.dialing = live, dialing
	p.mu.Unlock()
	if got := widenStep(p); got != 40*time.Second {
		t.Fatalf("an in-flight dial counted as held: step %v", got)
	}
}
