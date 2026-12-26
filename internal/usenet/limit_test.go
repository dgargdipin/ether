package usenet

import (
	"context"
	"errors"
	"net"
	"sync"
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
	ticket := dialTicket{widenGeneration: p.limit.widenGeneration, refusalRound: p.limit.refusalRound}
	p.mu.Unlock()
	return p.refused(err, ticket) != refusalFailed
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
	ticket := dialTicket{widenGeneration: p.limit.widenGeneration}
	p.mu.Unlock()
	tooMany := refusal("too many connections")
	if p.refused(tooMany, ticket) == refusalFailed {
		t.Fatal("capacity refusal was not handled")
	}
	if got := p.stats().MaxConnections; got != 2 {
		t.Fatalf("cap = %d, want the wave peak of 2", got)
	}
	widenTo(t, p)
	if p.refused(tooMany, ticket) == refusalFailed {
		t.Fatal("delayed capacity refusal was not handled")
	}
	if got := p.stats().MaxConnections; got != 3 {
		t.Fatalf("old refusal lowered a widened cap to %d, want 3", got)
	}
}

// A cancelled fetch closes its socket; a server still counting that socket
// refuses the immediate redial. When that socket accounts for the refusal
// (the pool runs at the server's limit), it is retried after a short pause
// rather than learned as a limit or counted against the breaker, however
// long the server takes. When it cannot (the pool is configured above what
// the server allows), the refusal is a limit, however recent the close.
func TestTeardownRefusalRetried(t *testing.T) {
	run := func(t *testing.T, conns int) (ProviderStats, error) {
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
		f := newFetcher(t, []config.UsenetProvider{s.Provider("p", conns)}, Options{
			BackoffMin: time.Minute, BackoffMax: time.Minute,
			KeepAlive: -1,
			limits:    limitTiming{refusalPause: time.Nanosecond},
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
		_, err := f.Body(ctx, "a@x", nil, core.PriorityLive)
		if got := s.Stats().Rejected; got != 1 {
			t.Fatalf("server refused %d dials, want 1 (redial error: %v)", got, err)
		}
		return statsFor(f, "p"), err
	}
	t.Run("teardown", func(t *testing.T) {
		st, err := run(t, 1)
		if err != nil {
			t.Fatalf("redial after cancel failed: %v", err)
		}
		if st.TeardownRefusals != 1 || st.LimitRefusals != 0 || st.LimitLearned || st.MaxConnections != 1 || st.State != StateOK || st.Errors != 0 {
			t.Fatalf("teardown refusal treated as a limit: %+v", st)
		}
	})
	t.Run("not ours", func(t *testing.T) {
		st, err := run(t, 2)
		if err != nil {
			t.Fatalf("capacity retry below the configured size failed: %v", err)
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

// setDialsLocked puts est established sockets and inflight handshakes on p.
// p.mu must be held.
func setDialsLocked(p *pool, est, inflight int) {
	if p.limit.dialing == 0 {
		p.limit.dialPeak = est
	}
	p.live, p.limit.dialing = est+inflight, inflight
	p.limit.dialPeak = max(p.limit.dialPeak, est)
}

// refuseDial refuses one dial reserved with ticket while est sockets are
// established and others more handshakes are in flight, without opening
// sockets. Those others stay in flight until a later call leaves none. It
// reports whether the refusal was excused as teardown.
func refuseDial(p *pool, ticket dialTicket, est, others int) bool {
	p.mu.Lock()
	setDialsLocked(p, est, others+1)
	p.mu.Unlock()
	before := p.teardownRefusals.Load()
	p.refused(refusal("too many connections"), ticket)
	p.mu.Lock()
	p.live--
	p.limit.dialing--
	p.mu.Unlock()
	return p.teardownRefusals.Load() > before
}

// acceptDial completes one dial reserved now, leaving est sockets established
// and others handshakes still in flight.
func acceptDial(p *pool, est, others int) {
	acceptDialTicket(p, ticketNow(p), est, others)
}

// acceptDialTicket is acceptDial for a dial reserved with ticket.
func acceptDialTicket(p *pool, ticket dialTicket, est, others int) {
	p.mu.Lock()
	setDialsLocked(p, est-1, others+1)
	resized := p.dialSucceededLocked(ticket)
	if others == 0 {
		p.live = 0 // the test pool holds no real sockets
	}
	p.mu.Unlock()
	if resized {
		p.applySize()
	}
}

// ticketNow is the ticket a dial reserved now would carry.
func ticketNow(p *pool) dialTicket {
	p.mu.Lock()
	defer p.mu.Unlock()
	return dialTicket{widenGeneration: p.limit.widenGeneration, refusalRound: p.limit.refusalRound}
}

func teardownPause(p *pool) (pause time.Duration, paused bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.teardownPauseLocked(), time.Now().Before(p.limit.dialAfter)
}

// Whether a refusal is the server still counting a socket Ether closed is
// decided from counts, never from how long ago the socket closed: our own
// sockets must reach the pool's size, a round of dials that raced the same
// teardown spends one excuse however many it refused, a pool excuses at most
// teardownRounds rounds in a row, only a dial accepted above a round's
// level (or a pool turned over without a refusal) ends that streak, and a
// dial the server
// accepts retires the closed sockets it could no longer be counting.
func TestTeardownRefusalNeedsOurSocketsAtTheLimit(t *testing.T) {
	newPool := func(t *testing.T) *pool {
		s := nntptest.Start(t, nntptest.Options{})
		f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 6)}, Options{limits: limitTiming{widen: time.Hour}})
		return poolFor(t, f, "p")
	}
	t.Run("below the pool's size is a limit", func(t *testing.T) {
		p := newPool(t)
		p.noteClose(1)
		// 3 established + 1 closed = 4 of 6: a server allowing 6 would
		// have accepted.
		if refuseDial(p, ticketNow(p), 3, 0) {
			t.Fatal("refusal our sockets cannot explain was excused")
		}
		if st := p.stats(); st.LimitRefusals != 1 || st.MaxConnections != 3 {
			t.Fatalf("limit not learned: %+v", st)
		}
	})
	t.Run("no closed socket is a limit", func(t *testing.T) {
		p := newPool(t)
		if refuseDial(p, ticketNow(p), 5, 0) {
			t.Fatal("refusal with no closed socket was excused")
		}
	})
	t.Run("one round per dial wave", func(t *testing.T) {
		p := newPool(t)
		p.noteClose(1)
		// Three dials in flight together, all refused for the one socket
		// still counted: one round, however many dials it refused, and
		// the dials that raced it share its verdict even as they drop out.
		wave := ticketNow(p)
		for i := range 3 {
			if !refuseDial(p, wave, 5, 2-i) {
				t.Fatalf("refusal %d of one wave not excused", i)
			}
		}
		// Each later round doubles the pause before the next dial.
		base := p.o.limits.refusalPause
		for round := 1; round <= teardownRounds; round++ {
			if round > 1 && !refuseDial(p, ticketNow(p), 5, 0) {
				t.Fatalf("round %d not excused", round)
			}
			if got, paused := teardownPause(p); got != base<<(round-1) || !paused {
				t.Fatalf("round %d: pause %v (paused %v), want %v", round, got, paused, base<<(round-1))
			}
		}
		// A server that keeps counting a closed socket holds the pool
		// below its size: a closed socket must not hide that forever.
		if refuseDial(p, ticketNow(p), 5, 0) {
			t.Fatalf("round %d excused", teardownRounds+1)
		}
		if st := p.stats(); st.TeardownRefusals != int64(teardownRounds+2) || st.LimitRefusals != 1 || st.MaxConnections != 5 {
			t.Fatalf("rounds: %+v", st)
		}
	})
	t.Run("a close every round does not hide a limit", func(t *testing.T) {
		// The server allows 5 of the pool's 6. Every round a socket
		// closes and its redial is accepted at 5, then the sixth dial is
		// refused: a fresh ghost each time, but the server never accepts
		// more than it refused at.
		p := newPool(t)
		base := p.o.limits.refusalPause
		for round := 1; ; round++ {
			p.noteClose(1)
			acceptDial(p, 5, 1)
			if round > 1 {
				if got, paused := teardownPause(p); !paused || got != base<<(round-2) {
					t.Fatalf("round %d: a redial at the refused level cleared the pause (%v, paused %v)", round, got, paused)
				}
			}
			if !refuseDial(p, ticketNow(p), 5, 0) {
				if round != teardownRounds+1 {
					t.Fatalf("learned in round %d, want %d", round, teardownRounds+1)
				}
				break
			}
			if round > teardownRounds {
				t.Fatalf("round %d excused", round)
			}
		}
		if st := p.stats(); st.LimitRefusals != 1 || st.MaxConnections != 5 {
			t.Fatalf("limit not learned: %+v", st)
		}
	})
	t.Run("a dial that raced the refusal does not end the streak", func(t *testing.T) {
		// Two dials in flight; one is refused at 4 established, the
		// other is accepted afterwards. The server admitted it at the
		// refusal: 5 is the level the server refused at, not above it.
		p := newPool(t)
		p.noteClose(2)
		wave := ticketNow(p)
		if !refuseDial(p, wave, 4, 1) {
			t.Fatal("teardown refusal learned")
		}
		acceptDialTicket(p, wave, 5, 0)
		if _, paused := teardownPause(p); !paused {
			t.Fatal("a dial that raced the refusal ended the streak")
		}
		acceptDial(p, 6, 0)
		if _, paused := teardownPause(p); paused {
			t.Fatal("pause kept after the server accepted more than it refused at")
		}
	})
	t.Run("a dial above the refused level ends the streak", func(t *testing.T) {
		p := newPool(t)
		p.noteClose(1)
		for range 2 {
			if !refuseDial(p, ticketNow(p), 5, 0) {
				t.Fatal("teardown refusal learned")
			}
		}
		// The server accepts a sixth socket: it allows more than the 5
		// it refused at, so those refusals were teardown.
		acceptDial(p, 6, 0)
		if _, paused := teardownPause(p); paused {
			t.Fatal("pause kept after the server accepted more than it refused at")
		}
		p.noteClose(1)
		if !refuseDial(p, ticketNow(p), 5, 0) {
			t.Fatal("a fresh teardown refusal was learned")
		}
		if got, _ := teardownPause(p); got != p.o.limits.refusalPause {
			t.Fatalf("a fresh streak starts at pause %v", got)
		}
	})
	t.Run("leftover ghosts do not stretch a later pause", func(t *testing.T) {
		// Two closed sockets excuse two rounds, then the server accepts
		// more than it refused at and the pool settles at 4 of 6, room
		// for both closed sockets. A later seek closes another and its
		// redial is refused: a new streak, at the shortest pause.
		p := newPool(t)
		p.noteClose(2)
		for range 2 {
			if !refuseDial(p, ticketNow(p), 4, 0) {
				t.Fatal("teardown refusal learned")
			}
		}
		acceptDial(p, 5, 0)
		acceptDial(p, 4, 0)
		p.noteClose(1)
		if !refuseDial(p, ticketNow(p), 4, 0) {
			t.Fatal("teardown refusal learned")
		}
		if got, _ := teardownPause(p); got != p.o.limits.refusalPause {
			t.Fatalf("closed sockets from an earlier streak stretched the pause to %v", got)
		}
	})
	t.Run("a pool turned over without a refusal ends the streak", func(t *testing.T) {
		// Two rounds refused at 5, then demand falls: the pool runs at 4
		// and redials its whole size, one socket at a time, with no
		// refusal. A later refusal starts a new streak.
		p := newPool(t)
		p.noteClose(1)
		for range 2 {
			if !refuseDial(p, ticketNow(p), 5, 0) {
				t.Fatal("teardown refusal learned")
			}
		}
		for i := range 6 {
			if _, paused := teardownPause(p); !paused {
				t.Fatalf("streak ended after %d dials accepted below the refused level", i)
			}
			acceptDial(p, 4, 0)
		}
		if _, paused := teardownPause(p); paused {
			t.Fatal("streak kept after the pool turned over without a refusal")
		}
		p.noteClose(1)
		if !refuseDial(p, ticketNow(p), 5, 0) {
			t.Fatal("teardown refusal learned")
		}
		if got, _ := teardownPause(p); got != p.o.limits.refusalPause {
			t.Fatalf("a settled streak stretched the pause to %v", got)
		}
	})
	t.Run("accepted dial retires ghosts", func(t *testing.T) {
		p := newPool(t)
		p.noteClose(1) // 5 established + 1 closed
		// The server accepts a sixth socket: it was not counting the
		// closed one, so a refusal at 5 established is a limit.
		acceptDial(p, 6, 0)
		if refuseDial(p, ticketNow(p), 5, 0) {
			t.Fatal("refusal excused by a socket the server had retired")
		}
	})
	t.Run("accepted dial keeps ghosts it cannot rule out", func(t *testing.T) {
		p := newPool(t)
		p.noteClose(1) // closed while the pool was not full
		// Two dials accepted at 4 and 5 established: room for the closed
		// socket both times, so it may still be counted.
		acceptDial(p, 4, 0)
		acceptDial(p, 5, 0)
		if !refuseDial(p, ticketNow(p), 5, 0) {
			t.Fatal("refusal explained by a closed socket was learned")
		}
	})
	t.Run("a replacement pool inherits ghosts", func(t *testing.T) {
		s := nntptest.Start(t, nntptest.Options{})
		cfg := s.Provider("p", 6)
		f := newFetcher(t, []config.UsenetProvider{cfg}, Options{limits: limitTiming{widen: time.Hour}})
		old := poolFor(t, f, "p")
		old.noteClose(1)
		cfg.Connections = 7
		f.Update([]config.UsenetProvider{cfg})
		p := poolFor(t, f, "p")
		if p == old {
			t.Fatal("pool not replaced")
		}
		// A socket of the old pool closes after the replacement exists.
		b := old.sockets
		b.mu.Lock()
		if b.open == nil {
			b.open = make(map[socketOwner]int)
		}
		b.open[old.socketOwner]++
		b.mu.Unlock()
		b.release(old.socketOwner, time.Second)
		// 5 established + 2 closed by the old pool reach 7.
		if !refuseDial(p, ticketNow(p), 5, 0) {
			t.Fatal("refusal explained by the old pool's closed sockets was learned")
		}
		p.mu.Lock()
		ghosts := p.limit.ghosts
		p.mu.Unlock()
		if ghosts != 2 {
			t.Fatalf("replacement holds %d ghosts, want 2", ghosts)
		}
	})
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
