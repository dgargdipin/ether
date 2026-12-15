package usenet

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// Read-ahead may queue a second BODY per socket only on a provider whose
// sampled round trip is a large share of an article fetch; with too few
// samples, or pipelining disabled, slots equal connections.
func TestReadAheadSlotsFollowSoloRatio(t *testing.T) {
	for _, tc := range []struct {
		name       string
		depth      int
		n          int64
		rtt, fetch time.Duration
		want       int
	}{
		{"no samples", 0, 0, 0, 0, 7},
		{"too few samples", 0, readAheadGateSamples - 1, 80 * time.Millisecond, 130 * time.Millisecond, 7},
		{"below threshold", 0, readAheadGateSamples, 29 * time.Millisecond, 100 * time.Millisecond, 7},
		{"above threshold", 0, readAheadGateSamples, 31 * time.Millisecond, 100 * time.Millisecond, 14},
		{"pipelining off", 1, readAheadGateSamples, 80 * time.Millisecond, 130 * time.Millisecond, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{})
			f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 8)}, Options{BodyPipelineDepth: tc.depth})
			p := f.pools[0]
			setSolo(p, int(tc.n), tc.rtt, tc.fetch, 0)
			if got := f.ReadAheadConnections(); got != 7 {
				t.Fatalf("connections %d, want 7", got)
			}
			if got := f.ReadAheadSlots(); got != tc.want {
				t.Fatalf("slots %d, want %d", got, tc.want)
			}
		})
	}
}

// setSolo replaces the gate's samples with n first replies taken age ago.
func setSolo(p *pool, n int, rtt, fetch, age time.Duration) {
	p.latMu.Lock()
	defer p.latMu.Unlock()
	p.solo = [readAheadGateSamples]soloSample{}
	for range n {
		p.addSoloAtLocked(time.Now().Add(-age), rtt, fetch)
	}
}

func soloCount(p *pool) int {
	p.latMu.Lock()
	defer p.latMu.Unlock()
	n := 0
	for _, s := range p.solo {
		if !s.at.IsZero() {
			n++
		}
	}
	return n
}

// pipelineTwo runs a and b as one pipelined live batch on a three-socket
// pool with two sockets held, as TestBodyWorkerLeavesQueuedFlightsForPendingSiblings does.
func pipelineTwo(t *testing.T, s *nntptest.Server, p *pool) []*bodyFlight {
	t.Helper()
	for range 2 {
		c, err := p.get(context.Background(), core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { p.put(c, core.PriorityLive) })
	}
	var flights []*bodyFlight
	p.bodyMu.Lock()
	for _, id := range []string{"a@test", "b@test"} {
		if !p.bodyAdmission.TryAcquire(core.PriorityLive) {
			t.Fatal("admission")
		}
		key := bodyKey{id: id, prio: core.PriorityLive}
		fctx, cancel := context.WithCancelCause(context.Background())
		fl := &bodyFlight{key: key, ctx: fctx, cancel: cancel, done: make(chan struct{}), waiters: 1}
		p.bodyFlights[key] = fl
		p.bodyQueue[core.PriorityLive] = append(p.bodyQueue[core.PriorityLive], fl)
		flights = append(flights, fl)
	}
	p.bodyWorkers[core.PriorityLive]++
	p.bodyWG.Add(1)
	go p.bodyWorker(core.PriorityLive)
	p.bodyMu.Unlock()
	for _, fl := range flights {
		select {
		case <-fl.done:
		case <-time.After(5 * time.Second):
			t.Fatal("flight did not complete")
		}
	}
	p.bodyWG.Wait()
	return flights
}

// The second reply of a pipelined batch waited behind the first transfer, so
// only the first reply of a batch feeds the round-trip ratio.
func TestSoloSamplesSkipLaterPipelinedReplies(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@test", []byte("a"))
	addSeg(t, s, "b@test", []byte("b"))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 3)}, Options{KeepAlive: -1, BodyPipelineDepth: 4})
	p := f.pools[0]
	for _, fl := range pipelineTwo(t, s, p) {
		if fl.err != nil {
			t.Fatal(fl.err)
		}
	}
	if st := p.stats(); st.BODYBatches != 1 || st.BODYPipelined != 2 {
		t.Fatalf("batches %d pipelined %d, want one batch of two", st.BODYBatches, st.BODYPipelined)
	}
	n := soloCount(p)
	p.latMu.Lock()
	defer p.latMu.Unlock()
	if p.latency.n != 2 || n != 1 {
		t.Fatalf("samples: all %d, solo %d; want 2 and 1", p.latency.n, n)
	}
}

// When the connection drops on the first reply, the stranded second command
// is replayed alone: the failed batch adds no sample, the replay adds one.
func TestSoloSamplesAfterPipelineReplay(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@test", []byte("a"))
	addSeg(t, s, "b@test", []byte("b"))
	var dropped atomic.Bool
	s.SetFault(func(cmd, id string) nntptest.Fault {
		if cmd == "BODY" && id == "a@test" && dropped.CompareAndSwap(false, true) {
			return nntptest.Fault{Drop: true}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 3)}, Options{KeepAlive: -1, BodyPipelineDepth: 4})
	p := f.pools[0]
	fl := pipelineTwo(t, s, p)
	if fl[0].err == nil || fl[1].err != nil {
		t.Fatalf("errors %v and %v, want a dropped and b replayed", fl[0].err, fl[1].err)
	}
	if got := s.BodyRequests("b@test"); got != 1 {
		t.Fatalf("b served %d times, want once (by the replay)", got)
	}
	if n := soloCount(p); n != 1 {
		t.Fatalf("solo samples %d, want 1", n)
	}
}

// Samples older than readAheadGateIdle no longer open the gate, and the gate
// opens above readAheadGateOpen and closes only below readAheadGateClose.
func TestReadAheadGateExpiresAndHolds(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 8)}, Options{})
	p := f.pools[0]
	set := func(ratio float64, age time.Duration) {
		setSolo(p, readAheadGateSamples, time.Duration(ratio*float64(100*time.Millisecond)), 100*time.Millisecond, age)
	}
	for _, step := range []struct {
		ratio float64
		age   time.Duration
		want  int
	}{
		{0.6, readAheadGateIdle + time.Second, 7}, // stale samples
		{0.26, 0, 7},  // closed: needs more than readAheadGateOpen
		{0.31, 0, 14}, // opens
		{0.24, 0, 14}, // holds above readAheadGateClose
		{0.21, 0, 14},
		{0.19, 0, 7}, // closes
		{0.26, 0, 7}, // stays closed
		{0.6, 0, 14},
		{0.6, readAheadGateIdle + time.Second, 7}, // idle: closes and forgets
	} {
		set(step.ratio, step.age)
		if got := f.ReadAheadSlots(); got != step.want {
			t.Fatalf("ratio %.2f age %v: slots %d, want %d", step.ratio, step.age, got, step.want)
		}
	}
}

// Only first replies from the last minute count, and all sixteen must be
// that recent: sixteen samples spread over fifteen minutes say nothing about
// the path now.
func TestReadAheadGateCountsRecentSamplesOnly(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 8)}, Options{})
	p := f.pools[0]
	fill := func(spread time.Duration) {
		now := time.Now()
		p.latMu.Lock()
		defer p.latMu.Unlock()
		for i := range readAheadGateSamples {
			at := now.Add(-spread * time.Duration(readAheadGateSamples-1-i) / time.Duration(readAheadGateSamples-1))
			p.addSoloAtLocked(at, 60*time.Millisecond, 100*time.Millisecond)
		}
	}
	fill(15 * time.Minute)
	if got := f.ReadAheadSlots(); got != 7 {
		t.Fatalf("sixteen samples over fifteen minutes: slots %d, want 7", got)
	}
	fill(30 * time.Second)
	if got := f.ReadAheadSlots(); got != 14 {
		t.Fatalf("sixteen samples in the last minute: slots %d, want 14", got)
	}
}

// A provider whose own gate is closed never batches two read-ahead articles
// a stream queued on another provider's raised budget. With no gate open
// anywhere the batching rule is the one it always was.
func TestClosedGatePoolDoesNotBatchRaisedQueue(t *testing.T) {
	for _, raised := range []bool{true, false} {
		far := nntptest.Start(t, nntptest.Options{})
		near := nntptest.Start(t, nntptest.Options{})
		addSeg(t, near, "c@test", []byte("c"))
		addSeg(t, near, "d@test", []byte("d"))
		f := newFetcher(t, []config.UsenetProvider{far.Provider("far", 8), near.Provider("near", 8)}, Options{KeepAlive: -1, BodyPipelineDepth: 4})
		if raised {
			fp := f.pools[0]
			now := time.Now()
			fp.latMu.Lock()
			for range readAheadGateSamples {
				fp.addSoloAtLocked(now, 60*time.Millisecond, 100*time.Millisecond)
			}
			fp.latMu.Unlock()
		}
		conns, slots := f.ReadAheadConnections(), f.ReadAheadSlots()
		if raised != (slots > conns) {
			t.Fatalf("raised %v: slots %d, connections %d", raised, slots, conns)
		}
		st := batchBodies(t, f.pools[1], raised, false)
		if raised && (st.BODYBatches != 2 || st.BODYPipelined != 0) {
			t.Fatalf("closed gate beside an open one: batches %d, pipelined %d; want two single BODYs", st.BODYBatches, st.BODYPipelined)
		}
		if !raised && (st.BODYBatches != 1 || st.BODYPipelined != 2) {
			t.Fatalf("no gate open: batches %d, pipelined %d; want the existing two-deep batch", st.BODYBatches, st.BODYPipelined)
		}
	}
}

// Only fetches a stream queued past its connections on the raised budget
// follow the gate: a closed-gate provider batches its ordinary read-ahead two
// deep as it always did while another provider's gate is open, and an
// ordinary batch on an open-gate provider marks no tail.
func TestOrdinaryBatchesUnaffectedByRaise(t *testing.T) {
	far := nntptest.Start(t, nntptest.Options{})
	near := nntptest.Start(t, nntptest.Options{})
	for _, s := range []*nntptest.Server{far, near} {
		addSeg(t, s, "c@test", []byte("c"))
		addSeg(t, s, "d@test", []byte("d"))
	}
	f := newFetcher(t, []config.UsenetProvider{far.Provider("far", 8), near.Provider("near", 8)}, Options{KeepAlive: -1, BodyPipelineDepth: 4})
	setSolo(f.pools[0], readAheadGateSamples, 60*time.Millisecond, 100*time.Millisecond, 0)
	if f.ReadAheadSlots() <= f.ReadAheadConnections() {
		t.Fatal("gate did not open")
	}
	if st := batchBodies(t, f.pools[1], false, false); st.BODYBatches != 1 || st.BODYPipelined != 2 {
		t.Fatalf("closed gate, ordinary read-ahead: batches %d, pipelined %d; want the existing two-deep batch", st.BODYBatches, st.BODYPipelined)
	}
	fp := f.pools[0]
	var marked atomic.Bool
	fp.onBatchStarted = func() {
		fp.bodyMu.Lock()
		for _, fl := range fp.bodyFlights {
			if fl.behind {
				marked.Store(true)
			}
		}
		fp.bodyMu.Unlock()
	}
	if st := batchBodies(t, fp, false, false); st.BODYPipelined != 2 || marked.Load() {
		t.Fatalf("open gate, ordinary batch: pipelined %d, tail marked %v; want a two-deep batch with no tail", st.BODYPipelined, marked.Load())
	}
}

// A repair burst does not carry raised read-ahead past a closed gate: its
// tagged BODYs go one per socket, while untagged burst work batches as before.
func TestClosedGateHoldsRaisedBurst(t *testing.T) {
	for _, raised := range []bool{true, false} {
		far := nntptest.Start(t, nntptest.Options{})
		near := nntptest.Start(t, nntptest.Options{})
		addSeg(t, near, "c@test", []byte("c"))
		addSeg(t, near, "d@test", []byte("d"))
		f := newFetcher(t, []config.UsenetProvider{far.Provider("far", 8), near.Provider("near", 8)}, Options{KeepAlive: -1, BodyPipelineDepth: 4})
		setSolo(f.pools[0], readAheadGateSamples, 60*time.Millisecond, 100*time.Millisecond, 0)
		st := batchBodies(t, f.pools[1], raised, true)
		if raised && (st.BODYBatches != 2 || st.BODYPipelined != 0) {
			t.Fatalf("closed gate, raised burst: batches %d, pipelined %d; want two single BODYs", st.BODYBatches, st.BODYPipelined)
		}
		if !raised && (st.BODYBatches != 1 || st.BODYPipelined != 2) {
			t.Fatalf("closed gate, ordinary burst: batches %d, pipelined %d; want the existing batch", st.BODYBatches, st.BODYPipelined)
		}
	}
}

// batchBodies queues c, d and any extra IDs on p for one worker, raised as a
// stream's queue past its connections if so, inside a repair burst if burst,
// and returns p's stats once both are fetched.
func batchBodies(t *testing.T, p *pool, raised, burst bool, extraIDs ...string) ProviderStats {
	t.Helper()
	var flights []*bodyFlight
	p.bodyMu.Lock()
	for _, id := range append([]string{"<c@test>", "<d@test>"}, extraIDs...) {
		if !p.bodyAdmission.TryAcquire(core.PriorityReadahead) {
			t.Fatal("admission")
		}
		key := bodyKey{id: id, prio: core.PriorityReadahead}
		fctx, cancel := context.WithCancelCause(context.Background())
		if burst {
			fctx = context.WithValue(fctx, burstKey{}, time.Now().Add(time.Minute))
		}
		fl := &bodyFlight{key: key, ctx: fctx, cancel: cancel, done: make(chan struct{}), waiters: 1, raised: raised}
		p.bodyFlights[key] = fl
		p.bodyQueue[core.PriorityReadahead] = append(p.bodyQueue[core.PriorityReadahead], fl)
		flights = append(flights, fl)
	}
	p.bodyWorkers[core.PriorityReadahead]++
	p.bodyWG.Add(1)
	go p.bodyWorker(core.PriorityReadahead)
	p.bodyMu.Unlock()
	for _, fl := range flights {
		select {
		case <-fl.done:
		case <-time.After(5 * time.Second):
			t.Fatal("flight did not finish")
		}
		if fl.err != nil {
			t.Fatal(fl.err)
		}
	}
	return p.stats()
}

func TestRaisedRepairBurstStaysAtDepthTwo(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	for _, id := range []string{"c@test", "d@test", "e@test", "f@test"} {
		addSeg(t, s, id, []byte(id))
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 8)}, Options{KeepAlive: -1, BodyPipelineDepth: 4})
	p := f.pools[0]
	setSolo(p, readAheadGateSamples, 60*time.Millisecond, 100*time.Millisecond, 0)
	st := batchBodies(t, p, true, true, "<e@test>", "<f@test>")
	if st.BODYBatches != 2 || st.BODYPipelined != 4 {
		t.Fatalf("raised repair burst: %d batches, %d pipelined BODYs, want two pairs", st.BODYBatches, st.BODYPipelined)
	}
}
