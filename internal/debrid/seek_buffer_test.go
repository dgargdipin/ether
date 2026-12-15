package debrid

import (
	"bytes"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
)

func TestPassThroughDirectSeek(t *testing.T) {
	h := newHarness(t, 48<<20, "realdebrid")
	h.media.latency = 5 * time.Millisecond
	h.cacheEverywhere(testHash)
	cfg := h.svc.Config()
	cfg.ReadAheadChunks = -1
	h.svc.UpdateConfig(cfg)
	rel := torrentRelease("pass-through-seek")
	payload, err := h.svc.Acquire(t.Context(), rel)
	if err != nil {
		t.Fatal(err)
	}
	e := newFixtureEngine(h.svc, EngineOptions{
		Cache: segcache.OpenPassThrough(t.TempDir(), h.svc.log), BlockSize: testBlock, HedgeDelay: -1,
	})
	defer e.Close()
	src, err := e.Open(t.Context(), rel.ID, payload)
	if err != nil {
		t.Fatal(err)
	}
	s := src.(*httpSource)
	defer s.Close()

	// The fake index names the preceding keyframe for the forward seek.
	const target = 12 << 20
	const warmStart = target - 2*testBlock
	ctx := core.WithDirectSeekRead(t.Context(), core.DirectSeekRead{
		Span: func(off int64) (int64, int64) {
			if off == target {
				return warmStart, target + 1<<20
			}
			return 0, 0
		},
		Length: 1 << 20,
	})
	read := func(off, size int64) {
		t.Helper()
		got := make([]byte, size)
		if n, err := s.ReadAtContext(ctx, got, off); err != nil || n != len(got) || !bytes.Equal(got, h.media.data[off:off+size]) {
			t.Fatalf("read at %d: n=%d err=%v", off, n, err)
		}
		runs, _ := s.raCtx.Value(seekRunsKey{}).(*seekRuns)
		runs.wait()
	}

	const played = 5 << 20
	read(played, 3<<20)
	s.f.bmu.Lock()
	inOrdinaryLRU := s.f.mem.Contains(played / testBlock)
	s.f.bmu.Unlock()
	if inOrdinaryLRU {
		t.Fatal("skip-back target still in ordinary read-ahead memory")
	}
	before := h.media.requests.Load()
	read(played, testBlock)
	if got := h.media.requests.Load() - before; got != 0 {
		t.Fatalf("buffered skip-back opened %d provider runs", got)
	}

	cfg.ReadAheadChunks = 1
	h.svc.UpdateConfig(cfg)
	read(target, testBlock)
	h.media.mu.Lock()
	warmed := slices.Contains(h.media.ranges, fmt.Sprintf("bytes=%d-%d", warmStart, target-1))
	h.media.mu.Unlock()
	if !warmed {
		t.Fatal("cold seek did not warm the indexed keyframe range")
	}
	cfg.ReadAheadChunks = -1
	h.svc.UpdateConfig(cfg)
	before = h.media.requests.Load()
	read(warmStart, 2*testBlock)
	if got := h.media.requests.Load() - before; got != 0 {
		t.Fatalf("warmed range opened %d additional provider runs", got)
	}
	// Without an index, a cold backward seek still warms both preceding
	// runs. Follow-up ranges ask for them in descending order.
	const backward = 10 << 20
	cfg.ReadAheadChunks = 1
	h.svc.UpdateConfig(cfg)
	read(backward, testBlock)
	cfg.ReadAheadChunks = -1
	h.svc.UpdateConfig(cfg)
	before = h.media.requests.Load()
	read(backward-freshRunBlocks*testBlock, testBlock)
	read(backward-2*freshRunBlocks*testBlock, testBlock)
	if got := h.media.requests.Load() - before; got != 0 {
		t.Fatalf("backward follow-up ranges opened %d additional provider runs", got)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	e.historyMu.Lock()
	defer e.historyMu.Unlock()
	if got := e.history.Cost(); got != 0 {
		t.Fatalf("closed file retained %d history bytes", got)
	}
}
