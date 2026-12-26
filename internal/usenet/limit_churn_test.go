package usenet

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// A provider that comes to allow fewer connections than configured (another
// client took some of the account's connections) is learned within a few
// refusal rounds even while sockets keep closing: a seek drops a socket about
// every round, so there is nearly always a closed socket the server might
// still be counting. Until it is learned, refused handshakes are paced: no
// hammering.
//
// Runs in a synctest bubble on in-memory servers: every interval passes on
// the fake clock.
func TestLowerLimitLearnedUnderSocketChurn(t *testing.T) {
	synctest.Test(t, testLowerLimitLearnedUnderSocketChurn)
}

func testLowerLimitLearnedUnderSocketChurn(t *testing.T) {
	const (
		size    = 8
		limit   = 5
		readers = 12
		latency = 15 * time.Millisecond
		ids     = 32
		// A seek's article takes longer than abandonedBodyStatusWait to
		// answer, so the canceled request drops its socket.
		seekDelay = abandonedBodyStatusWait + 100*time.Millisecond
		// A streak of refusals is teardownRounds rounds excused, at
		// pauses of 0.5, 1, 2 and 4 s plus jitter, then a limit. Right
		// after the server lowers its limit the pool still holds more
		// sockets than it now allows, so the first caps it learns can lie
		// between 5 and 8: up to three streaks. A round refuses about the
		// dials beyond the limit, so the refused handshakes are bounded
		// by that many per round.
		maxLearn   = 40 * time.Second
		maxRefused = 3 * (teardownRounds + 1) * (size - limit)
	)
	s := nntptest.Start(t, nntptest.Options{Pipe: true, MaxConns: size, Latency: latency})
	for n := range ids {
		addSeg(t, s, fmt.Sprintf("a%d@x", n), []byte(fmt.Sprintf("article %d", n)))
	}
	for n := range 4 {
		addSeg(t, s, fmt.Sprintf("s%d@x", n), []byte(fmt.Sprintf("seek %d", n)))
	}
	prov := s.Provider("p", size)
	f := newFetcher(t, []config.UsenetProvider{prov}, Options{
		DialContext: nntptest.Dialer(s),
		limits:      limitTiming{widen: time.Hour},
	})
	var (
		mu      sync.Mutex
		lowered bool
		start   time.Time     // when the server lowered its limit
		before  int           // handshakes the server had refused by then
		learned time.Duration // fake time from start until the limit was learned
		refused int           // handshakes the server refused in that time
		done    = make(chan struct{})
	)
	var started sync.Map // seek article id -> chan struct{}
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		mu.Lock()
		if lowered && learned == 0 {
			// The cap is what the server carried at the refusal judged a
			// limit: a socket that just closed can leave it one or two
			// below, which widening restores.
			if st := statsFor(f, prov.ID); st.MaxConnections <= limit {
				learned, refused = time.Since(start), s.Stats().Rejected-before
				close(done)
			}
		}
		mu.Unlock()
		if cmd != "BODY" || !strings.HasPrefix(arg, "s") {
			return nntptest.Fault{}
		}
		if ch, ok := started.LoadAndDelete(arg); ok {
			close(ch.(chan struct{}))
		}
		return nntptest.Fault{Delay: seekDelay}
	})

	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	var next atomic.Int64
	for range readers {
		wg.Go(func() {
			for ctx.Err() == nil {
				_, _ = f.Body(ctx, fmt.Sprintf("a%d@x", next.Add(1)%ids), nil, core.PriorityLive)
			}
		})
	}
	// One seek at a time: each is canceled once the server starts
	// answering, so its socket is dropped mid-article.
	wg.Go(func() {
		for n := 0; ctx.Err() == nil; n++ {
			id := fmt.Sprintf("s%d@x", n%4)
			ch := make(chan struct{})
			started.Store(id, ch)
			sctx, scancel := context.WithCancel(ctx)
			fetched := make(chan struct{})
			go func() {
				defer close(fetched)
				_, _ = f.Body(sctx, id, nil, core.PriorityPrefetch)
			}()
			select {
			case <-ch:
			case <-fetched:
			case <-ctx.Done():
			}
			scancel()
			<-fetched
			started.Delete(id)
		}
	})

	// Run at the configured size with sockets closing, then take three of
	// the account's connections away.
	time.Sleep(5 * time.Second)
	if st := statsFor(f, prov.ID); st.MaxConnections != size || st.LimitRefusals != 0 {
		t.Fatalf("before the server lowered its limit: %+v", st)
	}
	mu.Lock()
	s.SetMaxConns(limit)
	lowered, start, before = true, time.Now(), s.Stats().Rejected
	mu.Unlock()
	select {
	case <-done:
	case <-time.After(time.Minute):
	}
	cancel()
	wg.Wait()

	st := statsFor(f, prov.ID)
	mu.Lock()
	defer mu.Unlock()
	t.Logf("learned after %v: %d handshakes refused, %d refusals retried as teardown, %d as a limit",
		learned, refused, st.TeardownRefusals, st.LimitRefusals)
	if learned == 0 {
		t.Fatalf("limit %d not learned within a minute on a pool of %d: %+v", limit, size, st)
	}
	if st.MaxConnections > limit || st.LimitRefusals == 0 {
		t.Fatalf("max connections %d, server allows %d: %+v", st.MaxConnections, limit, st)
	}
	if learned > maxLearn || refused > maxRefused {
		t.Fatalf("learned after %v with %d handshakes refused; want within %v and %d", learned, refused, maxLearn, maxRefused)
	}
}

// A server slow to let go of a socket Ether dropped keeps counting it after
// it sees the close. With seeks dropping sockets back to back it is holding
// a few at any moment, so the capacity it admits for this account really is
// lower than its limit, and a pool that learns that lower capacity is right
// to, as long as:
//
//   - a learned cap is never below the connections the server is actually
//     serving us, by its own count;
//   - refused handshakes stay bounded (no hammering);
//   - once the seeks stop, the cap widens back to the configured size
//     through the normal widening steps;
//   - viewers' reads keep completing with the right bytes.
//
// Telling this apart from a real limit would need the server's own socket
// count, which a client never sees, so whether a cap is learned depends on
// how the redials happen to interleave with the teardowns. Every assertion
// here holds either way; none requires a cap. What the seeks must do is make
// the server refuse redials at all.
//
// A refusal excused as our own teardown is not the provider failing: a
// viewer's read waits it out, even when the server holds every slot with
// sockets we dropped and none of ours is open.
//
// Runs in a synctest bubble on an in-memory server: every interval passes on
// the fake clock, and every check is a condition, never a wall-clock window.
func TestConnectionCapUnderSlowTeardownChurnRecovers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		teardown time.Duration
	}{
		// The server holds two to four dropped sockets at any moment:
		// later accepted dials explain the refusals, and no cap is learned.
		{"0.4s teardown", 400 * time.Millisecond},
		// It holds up to every slot for seconds: a streak of refusals can
		// outlast the teardown excuse, and a cap is learned.
		{"3s teardown", 3 * time.Second},
		{"4s teardown", 4 * time.Second},
		{"8s teardown", 8 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testConnectionCapUnderSlowTeardownChurn(t, tc.teardown) })
		})
	}
}

func testConnectionCapUnderSlowTeardownChurn(t *testing.T, teardown time.Duration) {
	const (
		size    = 8
		seekers = 4
		readers = 6
		latency = 15 * time.Millisecond
		ids     = 32
		// A seek's article takes longer than abandonedBodyStatusWait to
		// answer, so the canceled request drops its socket.
		seekDelay = abandonedBodyStatusWait + 100*time.Millisecond
		churnFor  = 30 * time.Second
		// A learned cap widens one connection per step: 5 s at first,
		// doubling up to this while a widened level is refused again.
		widenMax = 20 * time.Second
		// How often the pool and the server are compared, at moments when
		// every goroutine in the bubble is blocked, so their counts agree.
		sampleEvery = 5 * time.Millisecond
	)
	s := nntptest.Start(t, nntptest.Options{Pipe: true, MaxConns: size, Latency: latency, TeardownDelay: teardown})
	for n := range ids {
		addSeg(t, s, fmt.Sprintf("a%d@x", n), []byte(fmt.Sprintf("article %d", n)))
	}
	for n := range seekers * 4 {
		addSeg(t, s, fmt.Sprintf("s%d@x", n), []byte(fmt.Sprintf("seek %d", n)))
	}
	prov := s.Provider("p", size)
	f := newFetcher(t, []config.UsenetProvider{prov}, Options{
		DialContext: nntptest.Dialer(s),
		limits:      limitTiming{widenMax: widenMax},
	})
	p := poolFor(t, f, prov.ID)
	refusalPause := p.o.limits.refusalPause

	var started sync.Map // seek article id -> chan struct{}
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd != "BODY" || !strings.HasPrefix(arg, "s") {
			return nntptest.Fault{}
		}
		if ch, ok := started.LoadAndDelete(arg); ok {
			close(ch.(chan struct{}))
		}
		return nntptest.Fault{Delay: seekDelay}
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	seekCtx, stopSeeks := context.WithCancel(ctx)
	defer stopSeeks()
	var (
		wg      sync.WaitGroup
		next    atomic.Int64
		reads   atomic.Int64
		readErr atomic.Value
		capLow  atomic.Value // string: first cap found below what the server served
		ghosts  atomic.Int64 // most dropped sockets the server held at once
	)
	for range readers {
		wg.Go(func() {
			for ctx.Err() == nil {
				n := next.Add(1) % ids
				body, err := f.Body(ctx, fmt.Sprintf("a%d@x", n), nil, core.PriorityLive)
				switch {
				case ctx.Err() != nil:
				case err != nil:
					readErr.Store(err)
					time.Sleep(latency) // let the fake clock move
				case !bytes.Equal(body, []byte(fmt.Sprintf("article %d", n))):
					readErr.Store(fmt.Errorf("article %d: read %q", n, body))
				default:
					reads.Add(1)
				}
			}
		})
	}
	for k := range seekers {
		wg.Go(func() {
			for n := 0; seekCtx.Err() == nil; n++ {
				id := fmt.Sprintf("s%d@x", k*4+n%4)
				ch := make(chan struct{})
				started.Store(id, ch)
				sctx, scancel := context.WithCancel(seekCtx)
				fetched := make(chan struct{})
				go func() {
					defer close(fetched)
					_, _ = f.Body(sctx, id, nil, core.PriorityPrefetch)
				}()
				select {
				case <-ch:
				case <-fetched:
				case <-seekCtx.Done():
				}
				scancel()
				<-fetched
				started.Delete(id)
				time.Sleep(latency) // never spin, even when every seek fails
			}
		})
	}
	// The server serves our established sockets, handshakes still in
	// flight (they raise a cap when they complete) and sockets still
	// closing: a cap must cover the established ones.
	wg.Go(func() {
		for ctx.Err() == nil {
			time.Sleep(sampleEvery)
			synctest.Wait()
			p.mu.Lock()
			size, limited := p.effectiveLocked(), p.limitedLocked()
			pending := p.limit.dialing + p.limit.closing
			p.mu.Unlock()
			ss := s.Stats()
			if held := int64(ss.Active - ss.Serving); held > ghosts.Load() {
				ghosts.Store(held)
			}
			if served := ss.Serving - pending; limited && size < served && capLow.Load() == nil {
				capLow.Store(fmt.Sprintf("cap %d below the %d established sockets the server was serving (%d closed ones it still held)",
					size, served, ss.Active-ss.Serving))
			}
		}
	})

	start := time.Now()
	time.Sleep(churnFor)
	stopSeeks()
	churned := statsFor(f, prov.ID)
	refused := s.Stats().Rejected
	churnEnd := time.Now()
	// Each step is at most widenMax (plus jitter), and the cap can be as
	// low as one connection.
	recoverBy := churnEnd.Add(size * widenMax * 9 / 8)
	for statsFor(f, prov.ID).MaxConnections != size {
		if time.Now().After(recoverBy) {
			t.Fatalf("cap %d of %d did not widen back within %v of the seeks stopping",
				statsFor(f, prov.ID).MaxConnections, size, recoverBy.Sub(churnEnd))
		}
		time.Sleep(100 * time.Millisecond)
	}
	recovered := time.Since(churnEnd)
	cancel()
	wg.Wait()

	t.Logf("%v of seeks: server held up to %d dropped sockets, %d handshakes refused, %d refusals retried as teardown, %d taken as a limit; cap back to %d after %v",
		churnEnd.Sub(start), ghosts.Load(), refused, churned.TeardownRefusals, churned.LimitRefusals, size, recovered)
	if refused == 0 {
		t.Fatal("no handshake was refused: the server never held a dropped socket at the limit, so the seeks proved nothing")
	}
	if msg, _ := capLow.Load().(string); msg != "" {
		t.Fatal(msg)
	}
	// Refusal rounds are at least a refusal pause apart, and each refuses
	// the dials in flight, at most the pool's size.
	if bound := int(churnFor/refusalPause) * size; refused > bound {
		t.Fatalf("%d handshakes refused in %v, want at most %d", refused, churnFor, bound)
	}
	if err, _ := readErr.Load().(error); err != nil {
		t.Fatalf("a viewer's read failed: %v", err)
	}
	if reads.Load() == 0 {
		t.Fatal("no viewer read was served")
	}
}
