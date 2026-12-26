package debrid

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type reserveCDN struct {
	mu       sync.Mutex
	next     time.Time
	requests []int64
}

type pacedReserveBody struct {
	ctx    context.Context
	cdn    *reserveCDN
	blocks int
	ready  int
}

func (b *pacedReserveBody) Read(p []byte) (int, error) {
	if b.ready == 0 {
		if b.blocks == 0 {
			return 0, io.EOF
		}
		// A block per second on average, with deterministic jitter.
		delay := time.Second + time.Duration(2*(b.blocks%2)-1)*80*time.Millisecond
		b.cdn.mu.Lock()
		now := time.Now()
		if b.cdn.next.Before(now) {
			b.cdn.next = now
		}
		b.cdn.next = b.cdn.next.Add(delay)
		wait := b.cdn.next.Sub(now)
		b.cdn.mu.Unlock()
		if err := sleep(b.ctx, wait); err != nil {
			return 0, err
		}
		b.blocks--
		b.ready = testBlock
	}
	n := min(len(p), b.ready)
	b.ready -= n
	clear(p[:n])
	return n, nil
}

func (b *pacedReserveBody) Close() error { return nil }

func TestPlaybackReserveSharesPacedCDNWithDirectReader(t *testing.T) {
	const size = 48 * testBlock
	const start = 16 * testBlock
	h := newHarness(t, size, "torbox")
	h.cacheEverywhere(testHash)
	cfg := h.svc.Config()
	cfg.ChunkBytes = 12 * testBlock
	cfg.ReadAheadChunks = -1 // Exercise the explicit playback reserve without independent speculative reads.
	h.svc.UpdateConfig(cfg)
	rel := torrentRelease("reserve")
	payload, err := h.svc.Acquire(t.Context(), rel)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		cdn := new(reserveCDN)
		transport := startupTransport(func(req *http.Request) (*http.Response, error) {
			var first, last int64
			if _, err := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &first, &last); err != nil {
				return nil, err
			}
			cdn.mu.Lock()
			cdn.requests = append(cdn.requests, first)
			cdn.mu.Unlock()
			if err := sleep(req.Context(), 1400*time.Millisecond); err != nil {
				return nil, err
			}
			length := last - first + 1
			return &http.Response{
				StatusCode: http.StatusPartialContent,
				Header: http.Header{
					"Content-Range":  {fmt.Sprintf("bytes %d-%d/%d", first, last, size)},
					"Content-Length": {strconv.FormatInt(length, 10)},
				},
				ContentLength: length,
				Body:          &pacedReserveBody{ctx: req.Context(), cdn: cdn, blocks: int(length / testBlock)},
				Request:       req,
			}, nil
		})
		engine := newFixtureEngine(h.svc, EngineOptions{
			Inner: &fakeInner{}, Cache: newMemCache(), HedgeDelay: -1,
			BlockSize: testBlock, HTTPClient: &http.Client{Transport: transport},
		})
		defer engine.Close()
		opened, err := engine.Open(t.Context(), rel.ID, payload)
		if err != nil {
			t.Fatal(err)
		}
		defer opened.Close()
		src := opened.(*httpSource)

		window := new(core.WarmReadWindow)
		window.Observe(start) // the client has already requested ahead of its timeline
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := src.PrefetchPlaybackRange(ctx, window, 0, size)
			done <- err
		}()
		synctest.Wait()
		buf := make([]byte, testBlock)
		if _, err := src.ReadAtContext(ctx, buf, start); err != nil {
			t.Fatalf("opening read: %v", err)
		}
		// The player begins consuming after filling its opening buffer.
		time.Sleep(4 * time.Second)
		for off := int64(start + testBlock); off < size; off += testBlock {
			began := time.Now()
			n, err := src.ReadAtContext(ctx, buf, off)
			if n != len(buf) || err != nil || !bytes.Equal(buf, make([]byte, testBlock)) {
				t.Fatalf("direct read at %d = %d, %v", off, n, err)
			}
			if elapsed := time.Since(began); elapsed != 0 {
				t.Fatalf("client waited %s for the CDN after opening, at byte %d", elapsed, off)
			}
			time.Sleep(1200 * time.Millisecond)
		}
		if err := <-done; err != nil {
			t.Fatalf("reserve: %v", err)
		}
		synctest.Wait()
		cdn.mu.Lock()
		defer cdn.mu.Unlock()
		requests := cdn.requests
		if len(requests) != 3 || requests[0] != start || requests[1] != start+12*testBlock || requests[2] != start+24*testBlock {
			t.Fatalf("CDN requests = %v, want three successive fills starting at the client Range", requests)
		}
	})
}
