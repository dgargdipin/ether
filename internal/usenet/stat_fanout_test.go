package usenet

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func TestStatManyLiveFanOutShallowPipelines(t *testing.T) {
	const count, conns = 63, 16
	s := nntptest.Start(t, nntptest.Options{})
	ids := make([]string, count)
	for i := range ids {
		ids[i] = fmt.Sprintf("fan-%02d@x", i)
		addSeg(t, s, ids[i], []byte("x"))
	}
	addSeg(t, s, "live@x", []byte("body"))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", conns)}, Options{MinIdle: -1})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	ready := make(chan struct{})
	// Workers pull four-id batches from one shared queue in order: hold the
	// first STAT of each of the first fifteen batches.
	first := make(map[string]bool, conns-1)
	for k := range conns - 1 {
		first[ids[4*k]] = true
	}
	var arrived atomic.Int32
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "STAT" && first[arg] {
			if arrived.Add(1) == conns-1 {
				close(ready)
			}
			<-release
		}
		return nntptest.Fault{}
	})
	type result struct {
		found map[string]bool
		err   error
	}
	done := make(chan result, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		found, err := f.StatMany(ctx, ids)
		done <- result{found, err}
	}()
	select {
	case <-ready:
	case got := <-done:
		t.Fatalf("STAT batch returned before filling %d connections: %v", conns-1, got.err)
	}
	if st := f.pools[0].sem.stats(); st.InUse != conns-1 || st.Live != 0 {
		t.Fatalf("STAT holders did not leave a live slot: %+v", st)
	}
	if body, err := f.Body(ctx, "live@x", nil, core.PriorityLive); err != nil || string(body) != "body" {
		t.Fatalf("BODY while STAT connections are held = %q, %v", body, err)
	}
	// Unblock the STAT replies after BODY has finished on the reserved slot.
	unblock()
	got := <-done
	if got.err != nil || len(got.found) != count {
		t.Fatalf("StatMany = (%d, %v), want %d", len(got.found), got.err, count)
	}
	for _, id := range ids {
		if !got.found[id] {
			t.Fatalf("missing %s", id)
		}
	}
	if active := s.Stats().MaxActive; active != conns {
		t.Fatalf("peak connections = %d, want %d", active, conns)
	}
	// Fifteen workers take a four-id batch each; one of them then takes the
	// last three ids.
	if batches := f.pools[0].statBatches.Load(); batches != 16 {
		t.Fatalf("live STAT batches = %d, want 16 at depth four", batches)
	}
}

// Prefetch STAT batches must release their connection about every 16 STATs,
// so a background holder never keeps one for a 64-deep serial pipeline.
func TestPrefetchStatDepthCappedAt16(t *testing.T) {
	for _, learned := range []int{1, 16, 64} {
		for _, prio := range []core.Priority{core.PriorityPrefetch} {
			if d := statDepth(prio, learned, false); d > prefetchStatPipelineLimit || d < 1 {
				t.Fatalf("statDepth(prefetch, %d) = %d, want 1..%d", learned, d, prefetchStatPipelineLimit)
			}
		}
	}
	if d := statDepth(core.PriorityLive, 64, false); d > liveStatPipelineLimit {
		t.Fatalf("statDepth(live, 64) = %d, want <= %d", d, liveStatPipelineLimit)
	}

	// Integration: 100 prefetch STATs on one connection must go out in at
	// least ceil(100/16) = 7 pipelined batches, not two 64-deep ones.
	s := nntptest.Start(t, nntptest.Options{})
	ids := make([]string, 100)
	for i := range ids {
		ids[i] = fmt.Sprintf("pf-%03d@x", i)
		addSeg(t, s, ids[i], []byte("x"))
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{MinIdle: -1})
	bgCtx := core.WithBackgroundBudget(context.Background(), func(context.Context, string, string, int64) error { return nil })
	got, err := f.StatMany(bgCtx, ids)
	if err != nil || len(got) != len(ids) {
		t.Fatalf("prefetch StatMany = (%d, %v), want %d", len(got), err, len(ids))
	}
	if batches := f.pools[0].statBatches.Load(); batches < 7 {
		t.Fatalf("prefetch statBatches = %d, want >= 7 (depth <= 16)", batches)
	}
}
