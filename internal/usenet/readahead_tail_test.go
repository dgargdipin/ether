package usenet

import (
	"bytes"
	"context"
	"errors"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// tailRig holds a read-ahead batch of <a@test> then <b@test> on one socket
// of a provider whose pipelining gate is open.
// The server does not answer a until releaseA; holdLive, when set, also holds
// the first BODY b that arrives on another socket until releaseLive. No step
// waits on a clock: each side is held at a channel and the test opens them.
type tailRig struct {
	s       *nntptest.Server
	f       *Fetcher
	p       *pool
	a, b    *bodyFlight
	started chan struct{} // one per BODY batch on the wire
	liveAt  chan struct{} // closed when the held live BODY b reaches the server

	releaseA, releaseLive func()
}

func gateRelease(t *testing.T) (chan struct{}, func()) {
	ch := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(ch) }) }
	t.Cleanup(release)
	return ch, release
}

func newTailRig(t *testing.T, conns int, holdLive bool) *tailRig {
	t.Helper()
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@test", bytes.Repeat([]byte("a"), 64<<10))
	addSeg(t, s, "b@test", bytes.Repeat([]byte("b"), 64<<10))
	r := &tailRig{s: s, started: make(chan struct{}, 8), liveAt: make(chan struct{})}
	aGate, releaseA := gateRelease(t)
	liveGate, releaseLive := gateRelease(t)
	r.releaseA, r.releaseLive = releaseA, releaseLive
	var bodies atomic.Int32
	s.SetFault(func(cmd, id string) nntptest.Fault {
		switch {
		case cmd == "BODY" && id == "a@test":
			<-aGate
		case cmd == "BODY" && id == "b@test" && holdLive && bodies.Add(1) == 1:
			// a holds the batch socket, so the first BODY b to reach the
			// server is the live read's own.
			close(r.liveAt)
			<-liveGate
		}
		return nntptest.Fault{}
	})
	r.f = newFetcher(t, []config.UsenetProvider{s.Provider("p", conns)}, Options{KeepAlive: -1, BodyPipelineDepth: 4})
	r.p = r.f.pools[0]
	// A far link: the gate is open and streams may queue a second BODY.
	setSolo(r.p, readAheadGateSamples, 60*time.Millisecond, 100*time.Millisecond, 0)
	if r.f.ReadAheadSlots() <= r.f.ReadAheadConnections() {
		t.Fatal("gate did not open")
	}
	r.p.onBatchStarted = func() { r.started <- struct{}{} }
	return r
}

// queue adds the two read-ahead flights; one worker batches them.
func (r *tailRig) queue(t *testing.T) {
	t.Helper()
	p := r.p
	p.bodyMu.Lock()
	var flights []*bodyFlight
	for _, id := range []string{"<a@test>", "<b@test>"} {
		if !p.bodyAdmission.TryAcquire(core.PriorityReadahead) {
			t.Fatal("admission")
		}
		key := bodyKey{id: id, prio: core.PriorityReadahead}
		fctx, cancel := context.WithCancelCause(context.Background())
		fl := &bodyFlight{key: key, ctx: fctx, cancel: cancel, done: make(chan struct{}), waiters: 1}
		fl.raised = true // queued past the stream's connections
		p.bodyFlights[key] = fl
		p.bodyQueue[core.PriorityReadahead] = append(p.bodyQueue[core.PriorityReadahead], fl)
		flights = append(flights, fl)
	}
	r.a, r.b = flights[0], flights[1]
	p.bodyMu.Unlock()
}

func (r *tailRig) startWorker() {
	p := r.p
	p.bodyMu.Lock()
	p.bodyWorkers[core.PriorityReadahead]++
	p.bodyWG.Add(1)
	go p.bodyWorker(core.PriorityReadahead)
	p.bodyMu.Unlock()
}

func (r *tailRig) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-r.started:
	case <-time.After(5 * time.Second):
		t.Fatal("BODY batch not sent")
	}
}

// pipelined starts the batch and checks b went out second behind a.
func (r *tailRig) pipelined(t *testing.T) {
	t.Helper()
	r.queue(t)
	r.startWorker()
	r.waitStarted(t)
	r.p.bodyMu.Lock()
	behind := r.b.started && r.b.behind
	r.p.bodyMu.Unlock()
	if !behind {
		t.Fatal("b was not pipelined behind a")
	}
}

func waitDone(t *testing.T, fl *bodyFlight) {
	t.Helper()
	select {
	case <-fl.done:
	case <-time.After(5 * time.Second):
		t.Fatal("flight did not finish")
	}
}

type bodyResult struct {
	data []byte
	err  error
}

func (r *tailRig) liveB(ctx context.Context) <-chan bodyResult {
	out := make(chan bodyResult, 1)
	go func() {
		part, _, err := r.p.body(ctx, "<b@test>", nil, core.PriorityLive, nil)
		var data []byte
		if part != nil {
			data = part.Data
		}
		out <- bodyResult{data, err}
	}()
	return out
}

func wantB(t *testing.T, ch <-chan bodyResult, what string) {
	t.Helper()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("%s: %v", what, r.err)
		}
		if !bytes.Equal(r.data, bytes.Repeat([]byte("b"), 64<<10)) {
			t.Fatalf("%s: wrong data", what)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: no reply while a is held", what)
	}
}

func (r *tailRig) idle() int {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	return len(r.p.idle)
}

// Live wins: a live read of b fetches it on a free socket while b waits
// second behind a stalled a. When the speculative caller then leaves because
// the article arrived elsewhere, the tail is not cancelled: its reply is
// read off the socket after a's and discarded, and the socket goes back to
// the pool.
func TestLateTailReplyDrainedAfterLiveRead(t *testing.T) {
	r := newTailRig(t, 3, false)
	r.pipelined(t)
	sctx, scancel := context.WithCancelCause(context.Background())
	spec := make(chan error, 1)
	go func() { _, _, err := r.p.waitBody(sctx, r.b.key, r.b); spec <- err }()

	wantB(t, r.liveB(context.Background()), "live read of the tail")

	scancel(core.ErrArticleSuperseded)
	if err := <-spec; !errors.Is(err, context.Canceled) {
		t.Fatalf("speculative waiter: %v", err)
	}
	if r.b.ctx.Err() != nil {
		t.Fatal("tail already on the wire was cancelled; its socket would be cut")
	}
	r.releaseA()
	waitDone(t, r.a)
	waitDone(t, r.b)
	if r.a.err != nil || r.b.err != nil {
		t.Fatalf("batch: a %v, b %v", r.a.err, r.b.err)
	}
	if n := r.idle(); n != 2 {
		t.Fatalf("idle sockets %d, want 2 (batch and live sockets reusable)", n)
	}
	if n := r.s.Stats().Accepted; n != 2 {
		t.Fatalf("connections %d, want 2", n)
	}
}

// Speculative wins: the live read's own BODY b is on the wire, unanswered,
// when the tail's copy arrives first. The live caller then leaves because the
// article arrived elsewhere; its reply is still read and discarded, and that
// socket also goes back to the pool.
func TestLateLiveReplyDrainedAfterTail(t *testing.T) {
	r := newTailRig(t, 3, true)
	r.pipelined(t)
	lctx, lcancel := context.WithCancelCause(context.Background())
	live := r.liveB(lctx)
	r.waitStarted(t) // the live read's own batch
	r.p.bodyMu.Lock()
	own := r.p.bodyFlights[bodyKey{id: "<b@test>", prio: core.PriorityLive}]
	r.p.bodyMu.Unlock()
	if own == nil {
		t.Fatal("live read did not fetch on its own socket")
	}
	// Its BODY must reach the server before the tail's, held behind a.
	select {
	case <-r.liveAt:
	case <-time.After(5 * time.Second):
		t.Fatal("live BODY b did not reach the server")
	}

	r.releaseA()
	waitDone(t, r.a)
	waitDone(t, r.b)
	if r.b.err != nil || r.b.part == nil {
		t.Fatalf("tail: %v", r.b.err)
	}

	lcancel(core.ErrArticleSuperseded)
	if res := <-live; !errors.Is(res.err, context.Canceled) {
		t.Fatalf("live caller: %v", res.err)
	}
	if own.ctx.Err() != nil {
		t.Fatal("live BODY already on the wire was cancelled; its socket would be cut")
	}
	r.releaseLive()
	waitDone(t, own)
	if own.err != nil {
		t.Fatalf("drained live reply: %v", own.err)
	}
	if n := r.idle(); n != 2 {
		t.Fatalf("idle sockets %d, want 2 (batch and live sockets reusable)", n)
	}
	if n := r.s.BodyRequests("b@test"); n != 2 {
		t.Fatalf("b requested %d times, want 2", n)
	}
}

// With every live socket busy, a live read of the tail shares it, but only
// until a live socket frees: then it fetches there instead of waiting for a.
func TestLiveTailRacesNextLiveSocket(t *testing.T) {
	r := newTailRig(t, 3, false)
	r.pipelined(t)
	var held []*Conn
	for range 2 {
		c, err := r.p.get(context.Background(), core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	defer func() { r.p.put(held[1], core.PriorityLive) }()
	live := r.liveB(context.Background())
	for joined := false; !joined; {
		r.p.bodyMu.Lock()
		joined = r.b.liveWaiters == 1
		r.p.bodyMu.Unlock()
		select {
		case res := <-live:
			t.Fatalf("live read finished with every socket busy: %v", res.err)
		default:
		}
		runtime.Gosched()
	}
	r.p.put(held[0], core.PriorityLive)
	wantB(t, live, "live read after a socket freed")
}

// holdHedgeWrite lets the server receive BODY before the client finishes
// flushing the command.
type holdHedgeWrite struct {
	net.Conn
	release <-chan struct{}
}

func (c holdHedgeWrite) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if err == nil && bytes.HasPrefix(b, []byte("BODY ")) {
		<-c.release
	}
	return n, err
}

// A superseded hedge drains its reply and returns the socket without charging
// loss or waste, even if cancellation reaches the client during the write.
func TestSupersededLiveFetchChargesNoHedgeLoss(t *testing.T) {
	want := randData(8, 100_000)
	a, b, pa, pb := twoTiers(t, "a@x", want, 2, 4)
	aGate, releaseA := gateRelease(t)
	defer releaseA()
	bGate, releaseB := gateRelease(t)
	defer releaseB()
	primarySent := make(chan struct{}, 1)
	hedged := make(chan struct{}, 1)
	a.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "BODY" {
			primarySent <- struct{}{}
			<-aGate
		}
		return nntptest.Fault{}
	})
	b.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "BODY" {
			hedged <- struct{}{}
			<-bGate
		}
		return nntptest.Fault{}
	})
	writeGate, releaseWrite := gateRelease(t)
	defer releaseWrite()
	dialer := &net.Dialer{}
	f := newFetcher(t, []config.UsenetProvider{pa, pb}, Options{
		IdleReadTimeout: 10 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dialer.DialContext(ctx, network, addr)
			if err == nil && addr == b.Addr() {
				return holdHedgeWrite{Conn: c, release: writeGate}, nil
			}
			return c, err
		},
	})
	// Trigger the hedge by overtaking the primary once its BODY is on the wire.
	f.live.policy.floor = time.Hour
	f.live.policy.cold = time.Hour
	f.live.policy.overtakenFloor = 0
	const streamKey = "superseded-hedge"
	ctx, cancel := context.WithCancelCause(core.WithStreamKey(context.Background(), streamKey))
	defer cancel(nil)
	done := make(chan error, 1)
	go func() { _, err := f.Body(ctx, "a@x", nil, core.PriorityLive); done <- err }()
	select {
	case <-primarySent:
	case <-time.After(5 * time.Second):
		t.Fatal("no primary BODY sent")
	}
	f.live.end(f.live.begin(streamKey), true)
	select {
	case <-hedged:
	case <-time.After(5 * time.Second):
		t.Fatal("no hedge sent")
	}
	cancel(core.ErrArticleSuperseded)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("superseded fetch returned %v, want cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("live fetch did not end")
	}
	releaseA()
	releaseB()
	releaseWrite()
	target := f.pools[1]
	target.bodyWG.Wait()
	target.mu.Lock()
	idle := len(target.idle)
	target.mu.Unlock()
	if idle != 1 {
		t.Fatalf("superseded hedge returned %d idle sockets, want 1", idle)
	}
	if st := statsFor(f, "b"); st.Hedges != 1 || st.HedgeLosses != 0 || st.HedgeWastedBytes != 0 {
		t.Fatalf("superseded hedge charged: %+v", st)
	}
}

// A live fetch on the hedged path whose BODY is on the wire, cancelled because
// the article arrived by another fetch, lets the reply finish and keeps the
// socket: the provider fetch sees the cause, not a bare cancellation.
func TestSupersededHedgedLiveFetchDrains(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@test", bytes.Repeat([]byte("a"), 64<<10))
	gate, release := gateRelease(t)
	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "BODY" {
			<-gate
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{KeepAlive: -1, IdleReadTimeout: 10 * time.Second})
	p := f.pools[0]
	started := make(chan *bodyFlight, 4)
	p.onBatchStarted = func() {
		p.bodyMu.Lock()
		started <- p.bodyFlights[bodyKey{id: "<a@test>", prio: core.PriorityLive}]
		p.bodyMu.Unlock()
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan error, 1)
	go func() { _, err := f.Body(ctx, "a@test", nil, core.PriorityLive); done <- err }()
	var fl *bodyFlight
	select {
	case fl = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("BODY not sent")
	}
	if fl == nil {
		t.Fatal("no live flight on the wire")
	}
	cancel(core.ErrArticleSuperseded)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("live fetch did not end")
	}
	if fl.ctx.Err() != nil {
		t.Fatal("BODY on the wire was cancelled; its socket would be cut")
	}
	release()
	waitDone(t, fl)
	if fl.err != nil {
		t.Fatalf("drained reply: %v", fl.err)
	}
	p.mu.Lock()
	idle := len(p.idle)
	p.mu.Unlock()
	if idle != 1 || s.Stats().Accepted != 1 {
		t.Fatalf("idle %d, connections %d; want the one socket back in the pool", idle, s.Stats().Accepted)
	}
}

// unpropagated passes on its parent's values and cause but never its
// cancellation: contexts derived from it see the cause only by asking.
type unpropagated struct{ context.Context }

func (unpropagated) Done() <-chan struct{} { return nil }

// A hedge that fails after the live fetch was superseded, before that reaches
// the hedge's own context, is not charged as a loss either.
func TestHedgeFailingAfterSupersedeNotCharged(t *testing.T) {
	want := randData(8, 100_000)
	a, b, pa, pb := twoTiers(t, "a@x", want, 2, 4)
	aGate, releaseA := gateRelease(t)
	bGate, releaseB := gateRelease(t)
	hedged := make(chan struct{}, 1)
	a.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "BODY" {
			<-aGate
		}
		return nntptest.Fault{}
	})
	b.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "BODY" {
			hedged <- struct{}{}
			<-bGate
			return nntptest.Fault{Code: 503, Text: "busy"}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{pa, pb}, Options{IdleReadTimeout: 10 * time.Second})
	fastHedge(f, 20*time.Millisecond)
	inner, cancel := context.WithCancelCause(context.Background())
	ctx := unpropagated{inner}
	done := make(chan error, 1)
	go func() { _, err := f.Body(ctx, "a@x", nil, core.PriorityLive); done <- err }()
	select {
	case <-hedged:
	case <-time.After(5 * time.Second):
		t.Fatal("no hedge sent")
	}
	cancel(core.ErrArticleSuperseded)
	releaseB() // the hedge fails now
	f.pools[1].bodyWG.Wait()
	releaseA()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("live fetch did not end")
	}
	if st := statsFor(f, "b"); st.HedgeLosses != 0 || st.HedgeWastedBytes != 0 {
		t.Fatalf("superseded hedge charged: %+v", st)
	}
}

func TestRaisedAdmissionIsProviderLocal(t *testing.T) {
	r := newTailRig(t, 2, false)
	ctx := core.WithReadAheadRaised(context.Background())
	fetch := func(ctx context.Context, id string) <-chan error {
		out := make(chan error, 1)
		go func() {
			_, _, err := r.p.body(ctx, id, nil, core.PriorityReadahead, nil)
			out <- err
		}()
		return out
	}
	a := fetch(ctx, "<a@test>")
	r.waitStarted(t) // its only speculative socket stays occupied
	b := fetch(ctx, "<b@test>")
	waitFor := func(check func() bool) {
		t.Helper()
		for {
			r.p.bodyMu.Lock()
			ok := check()
			r.p.bodyMu.Unlock()
			if ok {
				return
			}
			runtime.Gosched()
		}
	}
	waitFor(func() bool { return r.p.raisedBodies == 2 })
	excessCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	excess := fetch(excessCtx, "<excess@test>")
	waitFor(func() bool { return r.p.raisedChanged != nil })
	cancel()
	if err := <-excess; !errors.Is(err, context.Canceled) {
		t.Fatalf("extra admission: %v, want cancellation", err)
	}
	r.releaseA()
	for _, reply := range []<-chan error{a, b} {
		if err := <-reply; err != nil {
			t.Fatal(err)
		}
	}
	if n := r.s.BodyRequests("excess@test"); n != 0 {
		t.Fatalf("over-budget BODY reached the provider %d times", n)
	}
}
