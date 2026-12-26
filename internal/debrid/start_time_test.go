package debrid

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
)

func TestSideReadNonDirectPlayTailPreservesReadAhead(t *testing.T) {
	const size = 16 << 20
	r := newEngineRig(t, size, -1)
	cfg := r.svc.Config()
	cfg.ReadAheadChunks = -1
	r.svc.UpdateConfig(cfg)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	s := src.(*httpSource)

	head := make([]byte, 4096)
	if n, err := s.ReadAtConcurrentContext(ctx, head, 0); err != nil || n != len(head) || !bytes.Equal(head, r.media.data[:len(head)]) {
		t.Fatalf("head read: n=%d err=%v", n, err)
	}
	s.mu.Lock()
	epoch := s.raCtx
	lastBefore := s.last
	s.mu.Unlock()

	// Probe the pinned EOF tail (e.g. MKV Cues) via non-DirectPlay loopback.
	// Use a 2-block offset before EOF so freshRunBlocks would span >1 block if uncapped.
	tailOff := int64(size - 2*testBlock)
	beforeReqs := len(mediaRanges(r.media))
	tail := make([]byte, 4096)
	if n, err := s.ReadAtConcurrentContext(ctx, tail, tailOff); err != nil || n != len(tail) || !bytes.Equal(tail, r.media.data[tailOff:tailOff+int64(len(tail))]) {
		t.Fatalf("tail read: n=%d err=%v", n, err)
	}

	s.mu.Lock()
	epochAfter := s.raCtx
	lastAfter := s.last
	s.mu.Unlock()
	if epoch.Err() != nil || epochAfter != epoch {
		t.Fatalf("non-DirectPlay tail side-read cancelled read-ahead epoch (err=%v same=%v)", epoch.Err(), epochAfter == epoch)
	}
	if lastAfter != lastBefore {
		t.Fatalf("non-DirectPlay tail side-read moved s.last from %d to %d", lastBefore, lastAfter)
	}

	ranges := mediaRanges(r.media)[beforeReqs:]
	wantRange := fmt.Sprintf("bytes=%d-%d", tailOff, tailOff+testBlock-1)
	if len(ranges) != 1 || ranges[0] != wantRange {
		t.Fatalf("tail side-read ranges = %v, want [%s] (capped to requested block, not freshRunBlocks)", ranges, wantRange)
	}
}

func TestSideReadNonDirectPlayHeadPreservesReadAhead(t *testing.T) {
	const size = 16 << 20
	r := newEngineRig(t, size, -1)
	cfg := r.svc.Config()
	cfg.ReadAheadChunks = -1
	r.svc.UpdateConfig(cfg)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	s := src.(*httpSource)

	const midOff = int64(8 << 20)
	mid := make([]byte, 4096)
	if n, err := s.ReadAtConcurrentContext(ctx, mid, midOff); err != nil || n != len(mid) || !bytes.Equal(mid, r.media.data[midOff:midOff+int64(len(mid))]) {
		t.Fatalf("mid read: n=%d err=%v", n, err)
	}
	s.mu.Lock()
	epoch := s.raCtx
	lastBefore := s.last
	s.mu.Unlock()

	beforeReqs := len(mediaRanges(r.media))
	head := make([]byte, 4096)
	if n, err := s.ReadAtConcurrentContext(ctx, head, 0); err != nil || n != len(head) || !bytes.Equal(head, r.media.data[:len(head)]) {
		t.Fatalf("head side-read: n=%d err=%v", n, err)
	}

	s.mu.Lock()
	epochAfter := s.raCtx
	lastAfter := s.last
	s.mu.Unlock()
	if epoch.Err() != nil || epochAfter != epoch {
		t.Fatalf("non-DirectPlay head side-read cancelled read-ahead epoch (err=%v same=%v)", epoch.Err(), epochAfter == epoch)
	}
	if lastAfter != lastBefore {
		t.Fatalf("non-DirectPlay head side-read moved s.last from %d to %d", lastBefore, lastAfter)
	}
	ranges := mediaRanges(r.media)[beforeReqs:]
	wantRange := fmt.Sprintf("bytes=0-%d", testBlock-1)
	if len(ranges) != 1 || ranges[0] != wantRange {
		t.Fatalf("head side-read ranges = %v, want [%s]", ranges, wantRange)
	}
}

func TestSideReadNonPinnedMidFileStillTriggersSeek(t *testing.T) {
	const size = 16 << 20
	r := newEngineRig(t, size, -1)
	cfg := r.svc.Config()
	cfg.ReadAheadChunks = -1
	r.svc.UpdateConfig(cfg)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	s := src.(*httpSource)

	head := make([]byte, 4096)
	if n, err := s.ReadAtConcurrentContext(ctx, head, 0); err != nil || n != len(head) {
		t.Fatalf("head read: n=%d err=%v", n, err)
	}
	s.mu.Lock()
	epoch := s.raCtx
	s.mu.Unlock()

	const midOff = int64(8 << 20)
	beforeReqs := len(mediaRanges(r.media))
	mid := make([]byte, 4096)
	if n, err := s.ReadAtConcurrentContext(ctx, mid, midOff); err != nil || n != len(mid) || !bytes.Equal(mid, r.media.data[midOff:midOff+int64(len(mid))]) {
		t.Fatalf("mid seek read: n=%d err=%v", n, err)
	}

	s.mu.Lock()
	epochAfter := s.raCtx
	lastAfter := s.last
	s.mu.Unlock()
	if epoch.Err() == nil || epochAfter == epoch {
		t.Fatalf("mid-file seek did not retire previous epoch (err=%v same=%v)", epoch.Err(), epochAfter == epoch)
	}
	if wantLast := midOff / testBlock; lastAfter != wantLast {
		t.Fatalf("mid-file seek s.last = %d, want %d", lastAfter, wantLast)
	}
	ranges := mediaRanges(r.media)[beforeReqs:]
	wantRange := fmt.Sprintf("bytes=%d-%d", midOff, midOff+freshRunBlocks*testBlock-1)
	if len(ranges) != 1 || ranges[0] != wantRange {
		t.Fatalf("mid-file seek ranges = %v, want [%s]", ranges, wantRange)
	}
}

func TestSideReadDirectPlayCachedModePreservesReadAhead(t *testing.T) {
	const size = 16 << 20
	r := newEngineRig(t, size, -1)
	cfg := r.svc.Config()
	cfg.ReadAheadChunks = -1
	r.svc.UpdateConfig(cfg)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	s := src.(*httpSource)

	if _, err := s.ReadAtContext(ctx, make([]byte, 4096), 0); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	epoch := s.raCtx
	lastBefore := s.last
	s.mu.Unlock()

	directCtx := core.WithDirectSeekRead(ctx, core.DirectSeekRead{
		Span:   func(int64) (int64, int64) { return 0, 0 },
		Length: 512 << 10,
	})
	tailOff := int64(size - testBlock)
	buf := make([]byte, 4096)
	if n, err := s.ReadAtContext(directCtx, buf, tailOff); err != nil || n != len(buf) || !bytes.Equal(buf, r.media.data[tailOff:tailOff+int64(len(buf))]) {
		t.Fatalf("cached direct-play tail probe: n=%d err=%v", n, err)
	}

	s.mu.Lock()
	epochAfter := s.raCtx
	lastAfter := s.last
	s.mu.Unlock()
	if epoch.Err() != nil || epochAfter != epoch {
		t.Fatalf("cached direct-play tail side-read cancelled read-ahead epoch")
	}
	if lastAfter != lastBefore {
		t.Fatalf("cached direct-play tail side-read moved s.last from %d to %d", lastBefore, lastAfter)
	}
}

func TestReadMetadataOpeningWarmReusedByLiveRead(t *testing.T) {
	for _, passThrough := range []bool{false, true} {
		name := "cached"
		if passThrough {
			name = "pass-through"
		}
		t.Run(name, func(t *testing.T) {
			const size = 16 << 20
			h := newHarness(t, size, "realdebrid")
			h.cacheEverywhere(testHash)
			cfg := h.svc.Config()
			cfg.ReadAheadChunks = -1
			h.svc.UpdateConfig(cfg)
			rel := torrentRelease("warm-reuse-" + name)
			pl, err := h.svc.Acquire(t.Context(), rel)
			if err != nil {
				t.Fatal(err)
			}
			var cache core.SegmentCache
			if passThrough {
				cache = segcache.OpenPassThrough(t.TempDir(), h.svc.log)
			} else {
				cache = newMemCache()
			}
			eng := newFixtureEngine(h.svc, EngineOptions{
				Cache:      cache,
				BlockSize:  testBlock,
				HedgeDelay: -1,
				Logger:     h.svc.log,
			})
			defer eng.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			src, err := eng.Open(ctx, rel.ID, pl)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			s := src.(*httpSource)

			const warmBytes = 8 * testBlock
			warmBuf := make([]byte, warmBytes)
			if n, err := s.ReadMetadataAtContext(ctx, warmBuf, 0); err != nil || n != warmBytes || !bytes.Equal(warmBuf, h.media.data[:warmBytes]) {
				t.Fatalf("ReadMetadataAtContext warm: n=%d err=%v", n, err)
			}
			before := h.media.requests.Load()

			liveBuf := make([]byte, warmBytes)
			if n, err := s.ReadAtConcurrentContext(ctx, liveBuf, 0); err != nil || n != warmBytes || !bytes.Equal(liveBuf, h.media.data[:warmBytes]) {
				t.Fatalf("live ReadAtConcurrentContext after warm: n=%d err=%v", n, err)
			}
			if got := h.media.requests.Load() - before; got != 0 {
				t.Fatalf("live read after ReadMetadataAtContext warm issued %d extra requests, want 0", got)
			}
		})
	}
}

func TestReadMetadataPartialCacheDoesNotOvershootLastBlock(t *testing.T) {
	const size = 16 << 20
	r := newEngineRig(t, size, -1)
	cfg := r.svc.Config()
	cfg.ReadAheadChunks = -1
	r.svc.UpdateConfig(cfg)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	s := src.(*httpSource)

	if _, err := s.ReadMetadataAtContext(ctx, make([]byte, 4*testBlock), 0); err != nil {
		t.Fatal(err)
	}
	beforeReqs := len(mediaRanges(r.media))
	got := make([]byte, 6*testBlock)
	if n, err := s.ReadMetadataAtContext(ctx, got, 0); err != nil || n != len(got) || !bytes.Equal(got, r.media.data[:len(got)]) {
		t.Fatalf("partial-cache ReadMetadataAtContext: n=%d err=%v", n, err)
	}
	ranges := mediaRanges(r.media)[beforeReqs:]
	wantRange := fmt.Sprintf("bytes=%d-%d", 4*testBlock, 6*testBlock-1)
	if len(ranges) != 1 || ranges[0] != wantRange {
		t.Fatalf("partial-cache metadata ranges = %v, want [%s] (must not overshoot lastBlock)", ranges, wantRange)
	}
}

func TestTailPrefetchSurvivesOpeningHeadSeekAndIsJoined(t *testing.T) {
	const size = 16 << 20
	r := newEngineRig(t, size, -1)
	cfg := r.svc.Config()
	cfg.ReadAheadChunks = 0 // allow tail prefetch while keeping transport controlled
	r.svc.UpdateConfig(cfg)

	tailStart := int64(size - tailPrefetchBytes)
	tailStarted := make(chan context.Context, 1)
	allowTail := make(chan struct{})
	var tailReqs atomic.Int32
	var tailOnce sync.Once

	baseClient := *r.eng.hc
	baseTransport := baseClient.Transport
	baseClient.Transport = deliveryTransport(func(req *http.Request) (*http.Response, error) {
		var start, end int64
		if _, err := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			return nil, err
		}
		if start >= tailStart {
			tailReqs.Add(1)
			tailOnce.Do(func() { tailStarted <- req.Context() })
			select {
			case <-allowTail:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		return baseTransport.RoundTrip(req)
	})
	r.eng.hc = &baseClient

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src, err := r.eng.Open(core.WithExplicitPlay(ctx), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	s := src.(*httpSource)

	var tailCtx context.Context
	select {
	case tailCtx = <-tailStarted:
	case <-ctx.Done():
		t.Fatal("startTailPrefetch never started")
	}

	// Opening live read triggers seek (s.last == -2 -> beginUrgentSeek).
	// Tail prefetch must survive on a multi-connection host.
	head := make([]byte, 4096)
	if n, err := s.ReadAtConcurrentContext(ctx, head, 0); err != nil || n != len(head) || !bytes.Equal(head, r.media.data[:len(head)]) {
		t.Fatalf("opening head read: n=%d err=%v", n, err)
	}
	if err := tailCtx.Err(); err != nil {
		t.Fatalf("opening head read cancelled in-flight startTailPrefetch: %v", err)
	}

	s.mu.Lock()
	epoch := s.raCtx
	lastBefore := s.last
	s.mu.Unlock()

	tailOff := int64(size - testBlock)
	s.f.bmu.Lock()
	tailFlight := s.f.flights[tailOff/testBlock]
	s.f.bmu.Unlock()
	if tailFlight == nil || !tailFlight.tailPrefetch {
		t.Fatalf("expected in-flight tailPrefetch flight for block %d, got %+v", tailOff/testBlock, tailFlight)
	}

	// Probe the final block of the tail while startTailPrefetch is still in flight;
	// it must join and promote the tail prefetch flight instead of stealing it.
	tailDone := make(chan error, 1)
	tailBuf := make([]byte, 4096)
	go func() {
		n, err := s.ReadAtConcurrentContext(ctx, tailBuf, tailOff)
		if err == nil && (n != len(tailBuf) || !bytes.Equal(tailBuf, r.media.data[tailOff:tailOff+int64(len(tailBuf))])) {
			err = fmt.Errorf("mismatched tail bytes: n=%d", n)
		}
		tailDone <- err
	}()
	waitFor(t, "tail side-read joins and promotes startTailPrefetch", func() bool {
		return tailFlight.demand.Load()
	})
	close(allowTail)
	if err := <-tailDone; err != nil {
		t.Fatalf("tail read joining startTailPrefetch: %v", err)
	}
	r.eng.wg.Wait()
	if got := tailReqs.Load(); got != 1 {
		t.Fatalf("tail HTTP requests = %d, want 1 (joined startTailPrefetch without stealing)", got)
	}
	s.mu.Lock()
	epochAfter := s.raCtx
	lastAfter := s.last
	s.mu.Unlock()
	if epoch.Err() != nil || epochAfter != epoch {
		t.Fatal("tail side-read cancelled read-ahead epoch")
	}
	if lastAfter != lastBefore {
		t.Fatalf("tail side-read moved s.last from %d to %d", lastBefore, lastAfter)
	}
}
