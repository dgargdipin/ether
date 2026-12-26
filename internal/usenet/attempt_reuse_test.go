package usenet

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// A caller whose attempt deadline expires mid-handshake must release its
// checkout immediately while the already-started high-RTT NNTP handshake
// finishes into the pool's idle set and serves the next press warm.
func TestDetachedHandshakeSurvivesCancelledAttempt(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{
		Username: "u",
		Password: "p",
		MaxConns: 1,
	})
	addSeg(t, s, "here@test", []byte("payload"))

	authEntered := make(chan struct{})
	releaseAuth := make(chan struct{})
	var authOnce sync.Once
	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "AUTHINFO" {
			authOnce.Do(func() {
				close(authEntered)
				<-releaseAuth
			})
		}
		return nntptest.Fault{}
	})

	f := newFetcher(t, []config.UsenetProvider{s.Provider("primary", 1)}, Options{})
	p := poolFor(t, f, "primary")

	attempt1, cancel1 := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() {
		_, err := f.Stat(attempt1, "here@test")
		errCh <- err
	}()

	<-authEntered
	cancel1()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled attempt returned %v, want context.Canceled", err)
	}
	if st := p.sem.stats(); st.InUse != 0 {
		t.Fatalf("cancelled attempt held semaphore slot: %+v", st)
	}

	// An immediate second press arrives while the single allowed handshake is
	// still finishing; it must wait for and claim that detached handshake
	// rather than failing at capacity or opening a second connection.
	second := make(chan error, 1)
	go func() {
		got, err := f.Body(t.Context(), "here@test", nil, core.PriorityLive)
		if err == nil && !bytes.Equal(got, []byte("payload")) {
			err = errors.New("payload mismatch")
		}
		second <- err
	}()

	waitPipeline(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.limit.detachedWaiters == 1
	})
	close(releaseAuth)

	if err := <-second; err != nil {
		t.Fatalf("second press failed to reuse completing handshake: %v", err)
	}
	st := statsFor(f, "primary")
	if st.Dials != 1 || s.Stats().Accepted != 1 || st.IdleConnections != 1 {
		t.Fatalf("expected 1 dial reused warm across attempts: pool=%+v server=%+v", st, s.Stats())
	}
}

// A cancelled or timed-out attempt blocked mid-body on a standard ~750 KiB
// Usenet segment over a high-RTT link must return immediately to the caller
// while draining the bounded remainder so the next press reuses the socket.
func TestCancelledMidBody750KiBDrainsAndReusesHighRTTSocket(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	payload := bytes.Repeat([]byte("x"), 768_000)
	addSeg(t, s, "seg750k@test", payload)
	addSeg(t, s, "next@test", []byte("warm"))

	bodyEntered := make(chan struct{})
	var bodyOnce sync.Once
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" && arg == "seg750k@test" {
			bodyOnce.Do(func() { close(bodyEntered) })
			// Send 222, yEnc headers, and the initial 32 KiB window, then pause
			// 220 ms (~1 high-RTT window) before streaming the rest of the 750 KiB body.
			return nntptest.Fault{
				BodyCut:   32 << 10,
				BodyDelay: 220 * time.Millisecond,
			}
		}
		return nntptest.Fault{}
	})

	f := newFetcher(t, []config.UsenetProvider{s.Provider("primary", 1)}, Options{})
	p := poolFor(t, f, "primary")

	// Warm the single connection first, then start a 750 KiB BODY fetch that
	// times out while blocked between TCP windows mid-body.
	if ok, err := f.Stat(t.Context(), "next@test"); err != nil || !ok {
		t.Fatalf("initial STAT = %v, %v", ok, err)
	}

	attempt1, cancel1 := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel1()
	_, err := f.Body(attempt1, "seg750k@test", nil, core.PriorityLive)
	<-bodyEntered
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timed-out BODY returned %v, want context.DeadlineExceeded", err)
	}

	// Wait for the background worker to finish draining the 750 KiB body back to idle.
	waitPipeline(t, func() bool {
		st := p.stats()
		return st.IdleConnections == 1 && st.ActiveConnections == 0
	})

	got, err := f.Body(t.Context(), "next@test", nil, core.PriorityLive)
	if err != nil || !bytes.Equal(got, []byte("warm")) {
		t.Fatalf("follow-up BODY on drained socket = %q, %v", got, err)
	}
	if st := statsFor(f, "primary"); st.Dials != 1 || s.Stats().Accepted != 1 {
		t.Fatalf("mid-body cancel discarded healthy socket: pool=%+v server=%+v", st, s.Stats())
	}
}

// When BODY <id> has already been flushed to the wire and the caller cancels
// while 222 is still in transit across a ~210 ms RTT link, the socket must
// absorb the incoming 222 + bounded yEnc body and return to the idle pool.
func TestCancelledPreStatusBodySurvivesHighRTTTransit(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	payload := bytes.Repeat([]byte("y"), 256<<10)
	addSeg(t, s, "transit@test", payload)
	addSeg(t, s, "after@test", []byte("reused"))

	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" && arg == "transit@test" {
			return nntptest.Fault{Delay: 180 * time.Millisecond}
		}
		return nntptest.Fault{}
	})

	f := newFetcher(t, []config.UsenetProvider{s.Provider("primary", 1)}, Options{})
	p := poolFor(t, f, "primary")
	batchStarted := make(chan struct{})
	var startOnce sync.Once
	p.onBatchStarted = func() {
		startOnce.Do(func() { close(batchStarted) })
	}

	ctx1, cancel1 := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() {
		_, err := f.Body(ctx1, "transit@test", nil, core.PriorityLive)
		errCh <- err
	}()

	<-batchStarted
	cancel1()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled pre-222 BODY returned %v, want context.Canceled", err)
	}

	waitPipeline(t, func() bool {
		st := p.stats()
		return st.IdleConnections == 1 && st.ActiveConnections == 0
	})

	got, err := f.Body(t.Context(), "after@test", nil, core.PriorityLive)
	if err != nil || !bytes.Equal(got, []byte("reused")) {
		t.Fatalf("follow-up BODY after pre-222 cancel = %q, %v", got, err)
	}
	if st := statsFor(f, "primary"); st.Dials != 1 || s.Stats().Accepted != 1 {
		t.Fatalf("pre-222 cancel discarded healthy socket: pool=%+v server=%+v", st, s.Stats())
	}
}
