package usenet

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/yenc"
)

// fastHedge shrinks the hedge delays so tests run in milliseconds; the
// relationships between them match defaultHedgePolicy.
func fastHedge(f *Fetcher, floor time.Duration) {
	f.live.policy.floor = floor
	f.live.policy.overtakenFloor = floor / 2
	f.live.policy.cold = floor
	f.live.policy.recheck = 20 * time.Millisecond
}

// stallBody stalls every BODY for ids mid-body (connection open, no bytes)
// for d.
func stallBody(s *nntptest.Server, d time.Duration, ids ...string) {
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd != "BODY" {
			return nntptest.Fault{}
		}
		for _, id := range ids {
			if arg == id {
				return nntptest.Fault{BodyDelay: d}
			}
		}
		return nntptest.Fault{}
	})
}

// waitGoroutines polls until the goroutine count falls back to base plus
// one fake-server handler per connection still open (idle pooled sockets).
func waitGoroutines(t *testing.T, base int, servers ...*nntptest.Server) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		want := base
		for _, s := range servers {
			want += s.Stats().Active
		}
		if runtime.NumGoroutine() <= want {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			t.Fatalf("goroutines = %d, want <= %d\n%s", runtime.NumGoroutine(), want, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// twoTiers returns a stalling primary-tier provider "a" and a healthy
// second-tier provider "b", both holding want under id.
func twoTiers(t *testing.T, id string, want []byte, aConns, bConns int) (a, b *nntptest.Server, pa, pb config.UsenetProvider) {
	t.Helper()
	a = nntptest.Start(t, nntptest.Options{})
	b = nntptest.Start(t, nntptest.Options{})
	addSeg(t, a, id, want)
	addSeg(t, b, id, want)
	pa, pb = a.Provider("a", aConns), b.Provider("b", bConns)
	pb.Priority = 1
	return a, b, pa, pb
}

// A stalled live BODY is hedged on the other provider; the hedge's bytes
// reach the caller, the stalled primary connection is cancelled and
// discarded, and nothing leaks.
func TestHedgeStalledLiveFetchWinsOnOtherProvider(t *testing.T) {
	want := randData(1, 200_000)
	a, b, pa, pb := twoTiers(t, "a@x", want, 2, 4)
	stallBody(a, 30*time.Second, "a@x")
	// The idle deadline is far away: only the hedge can answer quickly.
	f := newFetcher(t, []config.UsenetProvider{pa, pb}, Options{IdleReadTimeout: 10 * time.Second})
	fastHedge(f, 50*time.Millisecond)
	base := runtime.NumGoroutine()

	got, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("hedged fetch: len=%d err=%v", len(got), err)
	}
	if n := b.BodyRequests("a@x"); n != 1 {
		t.Fatalf("hedge BODYs on b = %d, want 1", n)
	}
	if st := statsFor(f, "b"); st.Hedges != 1 || st.HedgeWins != 1 || st.HedgeLosses != 0 {
		t.Fatalf("hedge stats on b: %+v", st)
	}
	if st := statsFor(f, "a"); st.Hedges != 0 || st.State != StateOK {
		t.Fatalf("stalled provider charged with hedges or a failure: %+v", st)
	}
	// The stalled primary is cancelled: its socket closes rather than
	// waiting out the stall, and no goroutine outlives the call.
	waitServerActive(t, a, 0)
	waitGoroutines(t, base, a, b)
	if st := statsFor(f, "a"); st.LiveConnections != 0 || st.ActiveConnections != 0 {
		t.Fatalf("stalled primary connection kept: %+v", st)
	}
	if st := statsFor(f, "b"); st.ActiveConnections != 0 || st.LiveConnections != 1 {
		t.Fatalf("hedge connection not returned to the pool: %+v", st)
	}
}

// With one provider, the hedge uses a fresh connection of the same pool
// while it has spare slots.
func TestHedgeSingleProviderFreshConnection(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	want := randData(3, 150_000)
	addSeg(t, s, "a@x", want)
	var bodies atomic.Int32
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" && bodies.Add(1) == 1 {
			return nntptest.Fault{BodyDelay: 30 * time.Second}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{IdleReadTimeout: 10 * time.Second})
	fastHedge(f, 50*time.Millisecond)
	base := runtime.NumGoroutine()

	got, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("len=%d err=%v", len(got), err)
	}
	if n := s.BodyRequests("a@x"); n != 2 {
		t.Fatalf("BODY requests = %d, want primary + hedge", n)
	}
	if st := statsFor(f, "p"); st.Hedges != 1 || st.HedgeWins != 1 {
		t.Fatalf("hedge stats: %+v", st)
	}
	waitServerActive(t, s, 1) // the stalled socket closed; the hedge's is idle
	waitGoroutines(t, base, s)
}

// Readahead and prefetch lanes never hedge, and block accounts are not
// hedge targets while the primary path is still working.
func TestHedgeOnlyLiveAndNeverBackfill(t *testing.T) {
	want := randData(5, 80_000)
	for _, tc := range []struct {
		name     string
		prio     core.Priority
		backfill bool
	}{
		{"readahead", core.PriorityReadahead, false},
		{"prefetch", core.PriorityPrefetch, false},
		{"live-backfill", core.PriorityLive, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b, pa, pb := twoTiers(t, "a@x", want, 2, 4)
			pb.Backfill = tc.backfill
			stallBody(a, 300*time.Millisecond, "a@x")
			f := newFetcher(t, []config.UsenetProvider{pa, pb}, Options{IdleReadTimeout: -1})
			fastHedge(f, 30*time.Millisecond)
			got, err := f.Body(context.Background(), "a@x", nil, tc.prio)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("len=%d err=%v", len(got), err)
			}
			if n := b.BodyRequests("a@x"); n != 0 {
				t.Fatalf("%s hedged to b %d times", tc.name, n)
			}
			if st := statsFor(f, "b"); st.Hedges != 0 {
				t.Fatalf("hedge stats: %+v", st)
			}
		})
	}
}

// The fetcher-wide cap holds concurrent hedges to one per eight primary
// slots: two stalled heads on six slots never hedge at once.
func TestHedgeGlobalCap(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{})
	b := nntptest.Start(t, nntptest.Options{})
	ids := []string{"h1@x", "h2@x"}
	want := map[string][]byte{}
	for i, id := range ids {
		want[id] = randData(int64(10+i), 60_000)
		addSeg(t, a, id, want[id])
		addSeg(t, b, id, want[id])
	}
	stallBody(a, 3*time.Second, ids...)
	b.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" {
			return nntptest.Fault{Delay: 300 * time.Millisecond}
		}
		return nntptest.Fault{}
	})
	pa, pb := a.Provider("a", 2), b.Provider("b", 4)
	pb.Priority = 1
	f := newFetcher(t, []config.UsenetProvider{pa, pb}, Options{IdleReadTimeout: -1})
	fastHedge(f, 50*time.Millisecond)
	if n := f.hedgeLimit(); n != 1 {
		t.Fatalf("hedge limit = %d, want 1", n)
	}
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() {
			got, err := f.Body(context.Background(), id, nil, core.PriorityLive)
			if err != nil || !bytes.Equal(got, want[id]) {
				t.Errorf("%s: len=%d err=%v", id, len(got), err)
			}
		})
	}
	wg.Wait()
	if st := b.Stats(); st.MaxActive != 1 {
		t.Fatalf("b served %d concurrent hedges, want 1", st.MaxActive)
	}
	if st := statsFor(f, "b"); st.Hedges != 2 || st.HedgeWins != 2 {
		t.Fatalf("hedges should run one after another: %+v", st)
	}
}

func TestHedgeAdmissionBounds(t *testing.T) {
	h := newLiveHedger()
	if !h.admit("x", 2) || h.admit("x", 2) {
		t.Fatal("a second hedge for one article was admitted")
	}
	if !h.admit("y", 2) || h.admit("z", 2) {
		t.Fatal("global cap not enforced")
	}
	h.release("x")
	if !h.admit("z", 2) {
		t.Fatal("released capacity not reusable")
	}
}

// A hedge winner must be a CRC-valid decode: a corrupt hedge loses and the
// primary's correct bytes are returned.
func TestHedgeCorruptResultDoesNotWin(t *testing.T) {
	want := randData(6, 120_000)
	a, b, pa, pb := twoTiers(t, "a@x", want, 2, 4)
	if err := b.Corrupt("a@x"); err != nil {
		t.Fatal(err)
	}
	stallBody(a, 400*time.Millisecond, "a@x")
	f := newFetcher(t, []config.UsenetProvider{pa, pb}, Options{IdleReadTimeout: -1})
	fastHedge(f, 50*time.Millisecond)
	got, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("len=%d err=%v", len(got), err)
	}
	if n := b.BodyRequests("a@x"); n != 1 {
		t.Fatalf("hedge BODYs = %d", n)
	}
	if st := statsFor(f, "b"); st.HedgeWins != 0 || st.HedgeLosses != 1 || st.HedgeWastedBytes == 0 {
		t.Fatalf("corrupt hedge accounting: %+v", st)
	}
}

// When the primary answers first, the stalled hedge is cancelled, its
// connection closed, and the loss and wasted bytes recorded.
func TestHedgeLoserCancelledWhenPrimaryWins(t *testing.T) {
	want := randData(7, 200_000)
	a, b, pa, pb := twoTiers(t, "a@x", want, 2, 4)
	stallBody(a, 250*time.Millisecond, "a@x")
	stallBody(b, 30*time.Second, "a@x")
	f := newFetcher(t, []config.UsenetProvider{pa, pb}, Options{IdleReadTimeout: 10 * time.Second})
	fastHedge(f, 50*time.Millisecond)
	base := runtime.NumGoroutine()
	got, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("len=%d err=%v", len(got), err)
	}
	waitServerActive(t, b, 0)
	waitGoroutines(t, base, a, b)
	st := statsFor(f, "b")
	if st.Hedges != 1 || st.HedgeLosses != 1 || st.HedgeWins != 0 || st.HedgeWastedBytes == 0 {
		t.Fatalf("loser accounting: %+v", st)
	}
	if st.State != StateOK || st.LiveConnections != 0 {
		t.Fatalf("cancelled hedge penalised its provider or kept its socket: %+v", st)
	}
}

// The caller cancelling a hedged fetch cancels both sides.
func TestHedgeCallerCancel(t *testing.T) {
	want := randData(12, 100_000)
	a, b, pa, pb := twoTiers(t, "a@x", want, 2, 4)
	stallBody(a, 30*time.Second, "a@x")
	stallBody(b, 30*time.Second, "a@x")
	f := newFetcher(t, []config.UsenetProvider{pa, pb}, Options{IdleReadTimeout: -1})
	fastHedge(f, 30*time.Millisecond)
	base := runtime.NumGoroutine()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := f.Body(ctx, "a@x", nil, core.PriorityLive); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	waitServerActive(t, a, 0)
	waitServerActive(t, b, 0)
	waitGoroutines(t, base, a, b)
	if n := b.BodyRequests("a@x"); n != 1 {
		t.Fatalf("hedges = %d", n)
	}
}

// BenchmarkHedgeStalledTTFB measures time to first byte against a provider
// stalled mid-body with production defaults (5s idle deadline, cold 1s
// hedge threshold). Run with -benchtime=1x.
func BenchmarkHedgeStalledTTFB(b *testing.B) {
	for _, mode := range []struct {
		name string
		off  bool
	}{{"unhedged", true}, {"hedged", false}} {
		b.Run(mode.name, func(b *testing.B) {
			want := randData(14, 700_000)
			sa := nntptest.Start(b, nntptest.Options{})
			sb := nntptest.Start(b, nntptest.Options{})
			pa, pb := sa.Provider("a", 4), sb.Provider("b", 4)
			pb.Priority = 1
			f := New([]config.UsenetProvider{pa, pb}, Options{Logger: quiet, MinIdle: -1})
			defer f.Close()
			f.live.policy.off = mode.off
			var total time.Duration
			n := 0
			for i := 0; b.Loop(); i++ {
				n++
				b.StopTimer()
				id := "bench" + string(rune('a'+i%26)) + "@x"
				sa.Remove(id)
				sb.Remove(id)
				opts := yenc.EncodeOptions{Name: "f.bin", Part: 1, Total: 1, FileSize: int64(len(want))}
				if _, err := sa.AddYenc(id, want, opts); err != nil {
					b.Fatal(err)
				}
				if _, err := sb.AddYenc(id, want, opts); err != nil {
					b.Fatal(err)
				}
				stallBody(sa, time.Minute, id)
				b.StartTimer()
				start := time.Now()
				if _, err := f.Body(context.Background(), id, nil, core.PriorityLive); err != nil {
					b.Fatal(err)
				}
				total += time.Since(start)
			}
			b.ReportMetric(float64(total.Milliseconds())/float64(n), "ttfb-ms")
		})
	}
}

// The blocking head may use the last free connection on its own account.
// A normal cold hedge would wait past the caller's deadline in this fixture.
func TestHedgeWindowHeadUsesLastFreeConnection(t *testing.T) {
	const id = "head@fixture"
	want := randData(17, 80_000)
	server := nntptest.Start(t, nntptest.Options{MaxConns: 2})
	addSeg(t, server, id, want)
	var first atomic.Bool
	started := make(chan struct{})
	server.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" && arg == id && first.CompareAndSwap(false, true) {
			close(started)
			return nntptest.Fault{BodyDelay: 20 * time.Second}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{server.Provider("fixture", 2)}, Options{IdleReadTimeout: 15 * time.Second})
	fastHedge(f, 100*time.Millisecond)
	f.live.policy.cold = 10 * time.Second

	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var full atomic.Bool
	ctx = core.WithUsenetWindowHead(ctx, full.Load)
	set := make(chan struct{})
	go func() {
		defer close(set)
		select {
		case <-started:
			full.Store(true)
		case <-ctx.Done():
		}
	}()
	got, err := f.Body(ctx, id, nil, core.PriorityLive)
	<-set
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("hedged read: len=%d err=%v", len(got), err)
	}
	if requests := server.BodyRequests(id); requests != 2 {
		t.Fatalf("BODY requests = %d, want primary and hedge", requests)
	}
	if max := server.Stats().MaxActive; max != 2 {
		t.Fatalf("peak connections = %d, want 2", max)
	}
	if st := statsFor(f, "fixture"); st.Hedges != 1 || st.HedgeWins != 1 {
		t.Fatalf("hedge counters: %+v", st)
	}
	waitServerActive(t, server, 1)
}
