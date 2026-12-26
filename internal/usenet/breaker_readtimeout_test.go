package usenet

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

// readTimeoutErr is the shape of a live "read tcp ...: i/o timeout".
func readTimeoutErr() error {
	return &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
}

// newReadTimeoutPool returns a pool with only the breaker wired, driven by a
// fake clock the test advances.
func newReadTimeoutPool(clock *time.Time) *pool {
	b := newBreaker(time.Second, time.Minute, DefaultFailThreshold, func() time.Time { return *clock })
	return &pool{brk: b}
}

func stateOf(p *pool) string {
	st, _, _, _ := p.brk.state()
	return st
}

func TestReadTimeoutOneOrTwoDoNotTrip(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	p := newReadTimeoutPool(&clock)
	for i := 1; i <= 2; i++ {
		p.failed(readTimeoutErr(), false, context.Background())
		if st := stateOf(p); st != StateOK {
			t.Fatalf("after %d read timeout(s) state = %q, want %q", i, st, StateOK)
		}
	}
}

func TestThreeConsecutiveReadTimeoutsTripEvenWhenSlow(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	p := newReadTimeoutPool(&clock)
	for range 2 {
		p.failed(readTimeoutErr(), false, context.Background())
		clock = clock.Add(time.Minute)
	}
	p.failed(readTimeoutErr(), false, context.Background())
	if st := stateOf(p); st != StateBackoff {
		t.Fatalf("after three read timeouts state = %q, want %q", st, StateBackoff)
	}
}

func TestReadTimeoutSuccessResetsStreak(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	p := newReadTimeoutPool(&clock)
	p.failed(readTimeoutErr(), false, context.Background())
	p.failed(readTimeoutErr(), false, context.Background())
	p.brk.success()
	p.failed(readTimeoutErr(), false, context.Background())
	p.failed(readTimeoutErr(), false, context.Background())
	if st := stateOf(p); st != StateOK {
		t.Fatalf("two timeouts after a BODY success state = %q, want %q", st, StateOK)
	}
	// A 430 reply is a completed command too and must end the streak.
	p.failed(ErrNoSuchArticle, false, context.Background())
	p.failed(readTimeoutErr(), false, context.Background())
	p.failed(readTimeoutErr(), false, context.Background())
	if st := stateOf(p); st != StateOK {
		t.Fatalf("two timeouts after a 430 state = %q, want %q", st, StateOK)
	}
	// A successful STAT (present or absent) also proves the command path.
	p.brk.connectOK(0)
	for range 2 {
		p.failed(readTimeoutErr(), false, context.Background())
	}
	if st := stateOf(p); st != StateOK {
		t.Fatalf("two timeouts after a STAT reply state = %q, want %q", st, StateOK)
	}
	p.failed(readTimeoutErr(), false, context.Background())
	if st := stateOf(p); st != StateBackoff {
		t.Fatalf("third consecutive timeout state = %q, want %q", st, StateBackoff)
	}
}

func TestConnectFailureStillTripsAsBefore(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	p := newReadTimeoutPool(&clock)
	if d := p.brk.connFailure(errors.New("dial")); d != 0 {
		t.Fatalf("first connect failure opened breaker for %v", d)
	}
	if d := p.brk.connFailure(errors.New("dial")); d == 0 {
		t.Fatal("second connect failure did not open breaker")
	}
	if st := stateOf(p); st != StateBackoff {
		t.Fatalf("state after connect failures = %q, want %q", st, StateBackoff)
	}
}

func TestTransportFailuresNeedEvidenceAcrossCommandSockets(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	p := newReadTimeoutPool(&clock)
	p.failed(&net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded}, false, context.Background())
	p.failed(io.ErrUnexpectedEOF, false, context.Background())
	if st := stateOf(p); st != StateOK {
		t.Fatalf("after failures on two sockets: state = %q, want %q", st, StateOK)
	}
	p.failed(readTimeoutErr(), false, context.Background())
	if st := stateOf(p); st != StateBackoff {
		t.Fatalf("three command socket failures state = %q, want %q", st, StateBackoff)
	}
}
