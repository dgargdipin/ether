package debrid

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestCheckReleasePrefetchesTailIntoCacheAndDeduplicates(t *testing.T) {
	const size = 8 << 20
	r := newEngineRig(t, size, -1)
	ok, err := r.eng.CheckRelease(context.Background(), r.rel.ID, r.pl)
	if !ok || err != nil {
		t.Fatalf("CheckRelease: ok=%v err=%v", ok, err)
	}
	firstTail := int((size - tailPrefetchBytes) / testBlock)
	lastTail := int((size - 1) / testBlock)
	waitFor(t, "tail prefetch after CheckRelease", func() bool {
		return r.cache.Has(r.rel.ID, firstTail) && r.cache.Has(r.rel.ID, lastTail)
	})
	r.eng.wg.Wait()
	before := r.media.requests.Load()

	// Repeat CheckRelease (cached-head path) and Open must not re-fetch the tail.
	if ok, err := r.eng.CheckRelease(context.Background(), r.rel.ID, r.pl); !ok || err != nil {
		t.Fatalf("second CheckRelease: ok=%v err=%v", ok, err)
	}
	src, err := r.eng.Open(core.WithExplicitPlay(context.Background()), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	r.eng.wg.Wait()
	// Only the 1-byte cached-head verification range GET should have run.
	if got := r.media.requests.Load() - before; got != 1 {
		t.Fatalf("repeat CheckRelease + Open issued %d media requests, want 1 (ranges=%v)", got, mediaRanges(r.media))
	}
}

func TestOpenPlaybackPrefetchesTailIntoCacheAndDeduplicates(t *testing.T) {
	const size = 8 << 20
	r := newEngineRig(t, size, -1)
	playCtx := core.WithExplicitPlay(context.Background())
	src, err := r.eng.Open(playCtx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	firstTail := int((size - tailPrefetchBytes) / testBlock)
	lastTail := int((size - 1) / testBlock)
	waitFor(t, "tail prefetch after Open", func() bool {
		return r.cache.Has(r.rel.ID, firstTail) && r.cache.Has(r.rel.ID, lastTail)
	})
	r.eng.wg.Wait()
	before := r.media.requests.Load()

	src2, err := r.eng.Open(playCtx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	if err := src2.Close(); err != nil {
		t.Fatal(err)
	}
	r.eng.wg.Wait()
	if got := r.media.requests.Load() - before; got != 0 {
		t.Fatalf("second Open issued %d extra media requests, want 0 (ranges=%v)", got, mediaRanges(r.media))
	}
}

func TestTailPrefetchSkipsSmallAndCompressedZipFiles(t *testing.T) {
	t.Run("small file", func(t *testing.T) {
		r := newEngineRig(t, pinnedHeadBytes, -1)
		src, err := r.eng.Open(core.WithExplicitPlay(context.Background()), r.rel.ID, r.pl)
		if err != nil {
			t.Fatal(err)
		}
		if err := src.Close(); err != nil {
			t.Fatal(err)
		}
		r.eng.wg.Wait()
		if got := r.media.requests.Load(); got != 0 {
			t.Fatalf("small file Open issued %d unsolicited range GETs: %v", got, mediaRanges(r.media))
		}
		if ok, err := r.eng.CheckRelease(context.Background(), r.rel.ID, r.pl); !ok || err != nil {
			t.Fatalf("small file CheckRelease: ok=%v err=%v", ok, err)
		}
		r.eng.wg.Wait()
		if got := r.media.requests.Load(); got != 1 {
			t.Fatalf("small file CheckRelease issued %d range GETs, want 1 head GET: %v", got, mediaRanges(r.media))
		}
	})

	t.Run("compressed zip", func(t *testing.T) {
		const size = 8 << 20
		r := newEngineRig(t, size, -1)
		p, err := DecodePayload(r.pl)
		if err != nil {
			t.Fatal(err)
		}
		p.Zip = &ZipMember{OuterSize: size, DataOffset: 0, CompSize: size, Method: 8}
		src, err := r.eng.Open(core.WithExplicitPlay(context.Background()), r.rel.ID, p.Encode())
		if err != nil {
			t.Fatal(err)
		}
		if err := src.Close(); err != nil {
			t.Fatal(err)
		}
		r.eng.wg.Wait()
		if got := r.media.requests.Load(); got != 0 {
			t.Fatalf("compressed zip Open issued %d unsolicited range GETs: %v", got, mediaRanges(r.media))
		}
	})
}

func TestEngineCloseWaitsForInFlightTailPrefetch(t *testing.T) {
	const size = 8 << 20
	r := newEngineRig(t, size, -1)
	entered := make(chan struct{})
	exited := make(chan struct{})
	var enterOnce, exitOnce sync.Once
	r.eng.hc = &http.Client{Transport: deliveryTransport(func(req *http.Request) (*http.Response, error) {
		enterOnce.Do(func() { close(entered) })
		<-req.Context().Done()
		exitOnce.Do(func() { close(exited) })
		return nil, req.Context().Err()
	})}
	src, err := r.eng.Open(core.WithExplicitPlay(context.Background()), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("tail prefetch never started")
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	r.eng.mu.Lock()
	whileInFlight := r.eng.openFiles[r.rel.ID]
	r.eng.mu.Unlock()
	if whileInFlight != 1 {
		t.Fatalf("openFiles[%s] while tail prefetch in flight = %d, want 1", r.rel.ID, whileInFlight)
	}
	if err := r.eng.Close(); err != nil {
		t.Fatal(err)
	}
	r.eng.mu.Lock()
	openCount := len(r.eng.openFiles)
	r.eng.mu.Unlock()
	if openCount != 0 {
		t.Fatalf("openFiles still holds %d entries after Close", openCount)
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight tail prefetch HTTP request did not cancel after Engine.Close")
	}
}
