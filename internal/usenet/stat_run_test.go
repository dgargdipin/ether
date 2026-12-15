package usenet

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// warmIdle opens n connections on p and returns them to the pool idle.
func warmIdle(t *testing.T, p *pool, n int) {
	t.Helper()
	conns := make([]*Conn, 0, n)
	for range n {
		c, err := p.get(t.Context(), core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	for _, c := range conns {
		p.put(c, core.PriorityLive)
	}
	if got := p.statIdleConns(); got != n {
		t.Fatalf("idle connections = %d, want %d", got, n)
	}
}

// statVerdicts runs StatStream and returns each id's verdict, failing the
// test if any id is reported twice.
func statVerdicts(t *testing.T, ctx context.Context, f *Fetcher, ids []string) map[string]bool {
	t.Helper()
	got := make(map[string]bool, len(ids))
	err := f.StatStream(ctx, ids, func(id string, present bool) bool {
		if _, dup := got[id]; dup {
			t.Errorf("%s reported twice", id)
		}
		got[id] = present
		return true
	})
	if err != nil {
		t.Fatalf("StatStream: %v", err)
	}
	return got
}

// A viewer-facing STAT sample spreads over connections that sit idle right
// now beyond the usual fan-out, and keeps to the usual fan-out while the
// provider is streaming.
func TestStatStreamBorrowsIdleConnectionsOnlyWhenNotStreaming(t *testing.T) {
	const conns, idle, count = 48, 40, 320
	s := nntptest.Start(t, nntptest.Options{Latency: 2 * time.Millisecond})
	ids := make([]string, count)
	for i := range ids {
		ids[i] = fmt.Sprintf("idle-%03d@x", i)
		addSeg(t, s, ids[i], []byte("x"))
	}
	run := func(t *testing.T, streaming bool) core.StatTraceStats {
		f := newFetcher(t, []config.UsenetProvider{s.Provider("p", conns)}, Options{MinIdle: -1})
		p := f.pools[0]
		warmIdle(t, p, idle)
		if streaming {
			// A viewer's BODY read holds a live slot.
			if err := p.sem.Acquire(t.Context(), core.PriorityLive); err != nil {
				t.Fatal(err)
			}
			defer p.sem.Release(core.PriorityLive)
		}
		trace := new(core.StatTrace)
		got := statVerdicts(t, core.WithStatTrace(t.Context(), trace), f, ids)
		if len(got) != count {
			t.Fatalf("decided %d of %d", len(got), count)
		}
		for id, present := range got {
			if !present {
				t.Fatalf("%s reported missing", id)
			}
		}
		if st := p.sem.stats(); st.InUse > st.Size {
			t.Fatalf("slots over size: %+v", st)
		}
		return trace.Stats()
	}
	t.Run("idle", func(t *testing.T) {
		st := run(t, false)
		if st.Conns <= liveStatFanout || st.Conns > idle {
			t.Fatalf("STAT used %d connections, want more than %d and at most the %d idle", st.Conns, liveStatFanout, idle)
		}
		if st.Depth != liveStatPipelineLimit {
			t.Fatalf("depth = %d, want %d on a provider answering one command at a time", st.Depth, liveStatPipelineLimit)
		}
	})
	t.Run("streaming", func(t *testing.T) {
		if st := run(t, true); st.Conns > liveStatFanout {
			t.Fatalf("STAT used %d connections while streaming, want at most %d", st.Conns, liveStatFanout)
		}
	})
}

// A borrowing worker never waits for a slot and never dials.
func TestStatBorrowNeverQueuesOrDials(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 3)}, Options{MinIdle: -1})
	p := f.pools[0]
	if _, err := p.borrowIdle(core.PriorityReadahead); err != errStatNoSpare {
		t.Fatalf("borrow without an idle connection = %v, want errStatNoSpare", err)
	}
	if n := s.Stats().Accepted; n != 0 {
		t.Fatalf("borrow dialled %d connections", n)
	}
	warmIdle(t, p, 1)
	c, err := p.borrowIdle(core.PriorityReadahead)
	if err != nil {
		t.Fatal(err)
	}
	p.put(c, core.PriorityReadahead)
	if !p.statCanBorrow(core.PriorityReadahead, false) {
		t.Fatal("idle provider not borrowable")
	}
	if err := p.sem.Acquire(t.Context(), core.PriorityLive); err != nil {
		t.Fatal(err)
	}
	if p.statCanBorrow(core.PriorityReadahead, true) {
		t.Fatal("extra STAT worker may borrow from a streaming provider")
	}
	p.sem.Release(core.PriorityLive)
}

// The deeper live STAT pipeline opens only on a provider whose recent
// pipelined batches were answered together.
func TestStatDepthDeepensOnlyWhenAnsweredTogether(t *testing.T) {
	if d := statDepth(core.PriorityLive, 64, false); d != liveStatPipelineLimit {
		t.Fatalf("live depth = %d, want %d", d, liveStatPipelineLimit)
	}
	if d := statDepth(core.PriorityLive, 64, true); d != liveStatTogetherLimit {
		t.Fatalf("live depth on a pipelining provider = %d, want %d", d, liveStatTogetherLimit)
	}
	if d := statDepth(core.PriorityReadahead, 2, true); d != 2 {
		t.Fatalf("learned stall limit ignored: depth %d", d)
	}
	if d := statDepth(core.PriorityPrefetch, 64, true); d != prefetchStatPipelineLimit {
		t.Fatalf("prefetch depth = %d, want %d", d, prefetchStatPipelineLimit)
	}

	now := time.Now()
	g := statPipeGate{now: func() time.Time { return now }}
	if g.together() {
		t.Fatal("gate open without samples")
	}
	for range statPipeSamples - 1 {
		g.note(10*time.Millisecond, 12*time.Millisecond)
	}
	if g.together() {
		t.Fatal("gate open before enough samples")
	}
	g.note(10*time.Millisecond, 12*time.Millisecond)
	if !g.together() {
		t.Fatal("gate closed after batches answered together")
	}
	// Four STATs served one after another: 10ms, then 30ms more.
	g.note(10*time.Millisecond, 40*time.Millisecond)
	if g.together() {
		t.Fatal("gate open after a serial batch")
	}
	for range statPipeSamples {
		g.note(10*time.Millisecond, 12*time.Millisecond)
	}
	now = now.Add(statPipeWindow + time.Second)
	if g.together() {
		t.Fatal("gate open on stale samples")
	}

	// In StatStream: the pass pulls 16-deep batches only from a provider
	// shown to answer together.
	s := nntptest.Start(t, nntptest.Options{})
	ids := make([]string, 64)
	for i := range ids {
		ids[i] = fmt.Sprintf("deep-%02d@x", i)
		addSeg(t, s, ids[i], []byte("x"))
	}
	for _, together := range []bool{false, true} {
		f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 5)}, Options{MinIdle: -1})
		p := f.pools[0]
		for range statPipeSamples {
			if together {
				p.statPipe.note(10*time.Millisecond, 11*time.Millisecond)
			} else {
				p.statPipe.note(10*time.Millisecond, 40*time.Millisecond)
			}
		}
		trace := new(core.StatTrace)
		if got := statVerdicts(t, core.WithStatTrace(t.Context(), trace), f, ids); len(got) != len(ids) {
			t.Fatalf("decided %d of %d", len(got), len(ids))
		}
		want := liveStatPipelineLimit
		if together {
			want = liveStatTogetherLimit
		}
		if d := trace.Stats().Depth; d != want {
			t.Fatalf("together=%v: depth %d, want %d", together, d, want)
		}
	}
}

// A batch stuck on one connection is re-sent on an idle connection of the
// same provider, the first answer wins, and the verdict is the one a run
// without the stall gives.
func TestStatStreamResendsStragglerSameVerdict(t *testing.T) {
	present := make([]string, 24)
	gone := make([]string, 6)
	var ids []string
	for i := range present {
		present[i] = fmt.Sprintf("have-%02d@x", i)
	}
	for i := range gone {
		gone[i] = fmt.Sprintf("gone-%02d@x", i)
	}
	for i := range present {
		ids = append(ids, present[i])
		if i%4 == 0 {
			ids = append(ids, gone[i/4])
		}
	}
	newServer := func(t *testing.T) *nntptest.Server {
		s := nntptest.Start(t, nntptest.Options{})
		for _, id := range present {
			addSeg(t, s, id, []byte("x"))
		}
		return s
	}
	baseline := statVerdicts(t, t.Context(), newFetcher(t, []config.UsenetProvider{newServer(t).Provider("p", 8)}, Options{MinIdle: -1}), ids)
	for _, slow := range []string{present[5], gone[2]} {
		t.Run(slow, func(t *testing.T) {
			s := newServer(t)
			var stalled atomic.Bool
			s.SetFault(func(cmd, arg string) nntptest.Fault {
				if cmd == "STAT" && arg == slow && stalled.CompareAndSwap(false, true) {
					return nntptest.Fault{Delay: 4 * time.Second}
				}
				return nntptest.Fault{}
			})
			f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 8)}, Options{MinIdle: -1})
			trace := new(core.StatTrace)
			started := time.Now()
			got := statVerdicts(t, core.WithStatTrace(t.Context(), trace), f, ids)
			took := time.Since(started)
			if !stalled.Load() {
				t.Fatal("stall never armed")
			}
			if took >= 3*time.Second {
				t.Fatalf("StatStream waited %v for the stalled connection", took)
			}
			if len(got) != len(baseline) {
				t.Fatalf("decided %d, baseline %d", len(got), len(baseline))
			}
			for id, want := range baseline {
				if got[id] != want {
					t.Fatalf("%s: present=%v, baseline %v", id, got[id], want)
				}
			}
			st := trace.Stats()
			if st.Resent == 0 || st.ResentWon == 0 || st.ResentWait < statHedgeMin {
				t.Fatalf("straggler not re-sent: %+v", st)
			}
		})
	}
}

// A prefetch (background) check never re-sends and never borrows.
func TestStatStreamPrefetchDoesNotHedge(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	ids := make([]string, 8)
	for i := range ids {
		ids[i] = fmt.Sprintf("bg-%d@x", i)
		addSeg(t, s, ids[i], []byte("x"))
	}
	var stalled atomic.Bool
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "STAT" && arg == ids[0] && stalled.CompareAndSwap(false, true) {
			return nntptest.Fault{Delay: time.Second}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{MinIdle: -1})
	trace := new(core.StatTrace)
	bg := core.WithBackgroundBudget(core.WithStatTrace(t.Context(), trace), func(context.Context, string, string, int64) error { return nil })
	if got := statVerdicts(t, bg, f, ids); len(got) != len(ids) {
		t.Fatalf("decided %d of %d", len(got), len(ids))
	}
	if st := trace.Stats(); st.Resent != 0 {
		t.Fatalf("prefetch re-sent %d ids", st.Resent)
	}
}

// Concurrent samples with stalls, early stops and cancellation share one
// fetcher without races and leave no worker behind.
func TestStatStreamConcurrentRaceSafe(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	var ids []string
	for i := range 120 {
		id := fmt.Sprintf("race-%03d@x", i)
		ids = append(ids, id)
		if i%17 != 0 {
			addSeg(t, s, id, []byte("x"))
		}
	}
	var n atomic.Int64
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "STAT" && n.Add(1)%23 == 0 {
			return nntptest.Fault{Delay: 400 * time.Millisecond}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 24)}, Options{MinIdle: -1})
	warmIdle(t, f.pools[0], 20)
	base := runtime.NumGoroutine()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if i%4 == 3 {
				time.AfterFunc(100*time.Millisecond, cancel)
			}
			trace := new(core.StatTrace)
			var calls atomic.Int64
			_ = f.StatStream(core.WithStatTrace(ctx, trace), ids, func(_ string, present bool) bool {
				calls.Add(1)
				// Odd runs stop at the first confirmed miss, like a health check.
				return present || i%2 == 0
			})
			_ = trace.Stats()
		}(i)
	}
	wg.Wait()
	waitGoroutines(t, base, s)
}
