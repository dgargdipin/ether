package debrid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

func TestHostSpanUsesTransferCost(t *testing.T) {
	const base = 8 << 20
	now := time.Unix(1000, 0)
	var spans hostSpans
	for _, tc := range []struct {
		host     string
		startup  time.Duration
		transfer time.Duration // 8 MiB body
		want     int64
	}{
		{"fast", 200 * time.Millisecond, 40 * time.Millisecond, base},
		{"slow", 1200 * time.Millisecond, 160 * time.Millisecond, 64 << 20},
		{"slow-link", 1200 * time.Millisecond, 2 * time.Second, base},
		{"intermediate", 500 * time.Millisecond, 150 * time.Millisecond, 32 << 20},
		{"capped", 1200 * time.Millisecond, 10 * time.Millisecond, 64 << 20},
	} {
		spans.record(tc.host, now, tc.startup, tc.transfer, base)
		if got := spans.span(tc.host, now, base); got != tc.want {
			t.Errorf("%s: got %d MiB, want %d MiB", tc.host, got>>20, tc.want>>20)
		}
		t.Logf("%s: %d MiB", tc.host, tc.want>>20)
	}
	if got := spans.span("unknown", now, base); got != base {
		t.Errorf("unknown host: got %d, want %d", got, base)
	}
	if got := spans.span("slow", now.Add(spanSampleTTL), base); got != base {
		t.Errorf("expired sample: got %d, want %d", got, base)
	}
	if got := spans.span("fast", now, 32<<20); got != 32<<20 {
		t.Errorf("configured span: got %d, want %d", got, 32<<20)
	}
}

// On a slow host the seek's request is the host's span, and like every
// read-ahead request it stays within the largest range request.
func TestAdaptiveSeekRequestKeepsRangeCap(t *testing.T) {
	const size, seek, rangeCap = 16 << 20, 4 << 20, 2 << 20
	r := newEngineRig(t, size, -1)
	cfg := r.svc.Config()
	cfg.ChunkBytes = rangeCap
	r.svc.UpdateConfig(cfg)
	payload, err := DecodePayload(r.pl)
	if err != nil {
		t.Fatal(err)
	}
	r.eng.spans.record(urlHost(payload.URL), r.eng.now(), 1200*time.Millisecond, 160*time.Millisecond, 8<<20)
	ranges := make(chan string, 8)
	client := *r.eng.hc
	transport := client.Transport
	client.Transport = deliveryTransport(func(req *http.Request) (*http.Response, error) {
		select {
		case ranges <- req.Header.Get("Range"):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		return transport.RoundTrip(req)
	})
	r.eng.hc = &client
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.(readAtContexter).ReadAtContext(ctx, make([]byte, 1), seek); err != nil {
		t.Fatal(err)
	}
	foregroundEnd := seek + rangeCap
	select {
	case got := <-ranges:
		if want := fmt.Sprintf("bytes=%d-%d", seek, foregroundEnd-1); got != want {
			t.Fatalf("foreground range %s, want %s", got, want)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Read-ahead requests can enter the transport in either order.
	want := fmt.Sprintf("bytes=%d-%d", foregroundEnd, foregroundEnd+rangeCap-1)
	for {
		select {
		case got := <-ranges:
			var start, end int64
			if _, err := fmt.Sscanf(got, "bytes=%d-%d", &start, &end); err != nil || end < start || end-start+1 > rangeCap {
				t.Fatalf("read-ahead range %s exceeds the cap or is invalid", got)
			}
			if got == want {
				return
			}
		case <-ctx.Done():
			t.Fatalf("waiting for read-ahead range %s: %v", want, ctx.Err())
		}
	}
}

// On a host with a measured start cost, a seek asks for the host's span in
// one request, instead of 4 MiB and then a refill that pays the start cost
// again. The request outlives a short first response, as a player's probe
// at the new position, and serves the response that follows. On an edge
// with no sample, or a fast one, the first request at a new position stays
// 4 MiB, as it does with fixed read-ahead. With the largest range request
// left at 0 or above the file the span covers the rest of it; with the owner's
// 8 MiB the seek's one request is 8 MiB, and the probe still does not make the
// playing response ask again inside it.
func TestAdaptiveSeekRequestsOneSpan(t *testing.T) {
	const size, seek = 16 << 20, 4 << 20
	small := fmt.Sprintf("bytes=%d-%d", seek, seek+freshRunBlocks*testBlock-1)
	for _, tc := range []struct {
		name    string
		startup time.Duration // 0: no sample for the host
		chunk   int64         // largest range request, 0 for the default
		fixed   int           // fixed read-ahead in chunks, 0 for adaptive
		first   string
		only    bool // no other request starts inside the first one
	}{
		{"slow host", 1200 * time.Millisecond, 64 << 20, 0, fmt.Sprintf("bytes=%d-%d", seek, size-1), true},
		{"slow host, default setting", 1200 * time.Millisecond, 0, 0, fmt.Sprintf("bytes=%d-%d", seek, size-1), true},
		{"slow host, owner set 8 MiB", 1200 * time.Millisecond, defaultMaxRunBytes, 0, fmt.Sprintf("bytes=%d-%d", seek, seek+defaultMaxRunBytes-1), true},
		{"slow host, fixed read-ahead", 1200 * time.Millisecond, 0, 4, small, false},
		{"unknown host", 0, 64 << 20, 0, small, false},
		{"fast host", 100 * time.Millisecond, 64 << 20, 0, small, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newEngineRig(t, size, -1)
			cfg := r.svc.Config()
			cfg.ChunkBytes = tc.chunk
			cfg.ReadAheadChunks = tc.fixed
			r.svc.UpdateConfig(cfg)
			payload, err := DecodePayload(r.pl)
			if err != nil {
				t.Fatal(err)
			}
			if tc.startup > 0 {
				r.eng.spans.record(urlHost(payload.URL), r.eng.now(), tc.startup, 160*time.Millisecond, 8<<20)
			}
			var mu sync.Mutex
			var ranges []string
			client := *r.eng.hc
			transport := client.Transport
			client.Transport = deliveryTransport(func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				ranges = append(ranges, req.Header.Get("Range"))
				mu.Unlock()
				return transport.RoundTrip(req)
			})
			r.eng.hc = &client
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			rc := src.(core.ConcurrentRangeReaderAt)
			// Each response reads under its own context, as playback does.
			// The first is a one-byte probe that ends before the media.
			probe, endProbe := context.WithCancel(ctx)
			if _, err := rc.ReadAtConcurrentContext(probe, make([]byte, 1), seek); err != nil {
				t.Fatal(err)
			}
			endProbe()
			buf := make([]byte, 1<<20)
			for off := int64(seek); off < size; off += int64(len(buf)) {
				n, err := rc.ReadAtConcurrentContext(ctx, buf, off)
				if err != nil && err != io.EOF {
					t.Fatalf("read at %d: %v", off, err)
				}
				if !bytes.Equal(buf[:n], r.media.data[off:off+int64(n)]) {
					t.Fatalf("content differs at %d", off)
				}
			}
			mu.Lock()
			got := slices.Clone(ranges)
			mu.Unlock()
			t.Log(got)
			if n := countOf(got, tc.first); n != 1 {
				t.Fatalf("ranges %v, want %s once, got %d", got, tc.first, n)
			}
			var firstEnd int64
			fmt.Sscanf(tc.first, "bytes=%d-%d", new(int64), &firstEnd)
			for _, rng := range got {
				var start, end int64
				if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
					t.Fatalf("range %q: %v", rng, err)
				}
				// An owner's setting caps every request. Left at the
				// default, a slow host's span may be up to 64 MiB.
				if tc.chunk > 0 && end-start+1 > tc.chunk || tc.chunk == 0 && end-start+1 > maxAdaptiveSpan {
					t.Fatalf("range %s exceeds the largest range request", rng)
				}
				if tc.only && rng != tc.first && start >= seek && start <= firstEnd {
					t.Fatalf("ranges %v: another request inside %s", got, tc.first)
				}
			}
		})
	}
}

// heldAfter passes the first n bytes of a body, then holds the rest until
// open closes or the request ends.
type heldAfter struct {
	io.ReadCloser
	ctx  context.Context
	n    int64
	open <-chan struct{}
}

func (b *heldAfter) Read(p []byte) (int, error) {
	if b.n <= 0 {
		select {
		case <-b.open:
		case <-b.ctx.Done():
			return 0, b.ctx.Err()
		}
		return b.ReadCloser.Read(p)
	}
	n, err := b.ReadCloser.Read(p[:min(int64(len(p)), b.n)])
	b.n -= int64(n)
	return n, err
}

// A range elsewhere while a seek's response is open (a header or index
// read) starts a new seek, but the open response keeps the request that
// serves it, as it keeps a 4 MiB first request today.
func TestSeekSpanServesItsResponseThroughOtherRange(t *testing.T) {
	const size, seek = 16 << 20, 8 << 20
	r := newEngineRig(t, size, -1)
	payload, err := DecodePayload(r.pl)
	if err != nil {
		t.Fatal(err)
	}
	r.eng.spans.record(urlHost(payload.URL), r.eng.now(), 1200*time.Millisecond, 160*time.Millisecond, 8<<20)
	span := fmt.Sprintf("bytes=%d-%d", seek, size-1)
	open := make(chan struct{})
	var mu sync.Mutex
	var ranges []string
	client := *r.eng.hc
	transport := client.Transport
	client.Transport = deliveryTransport(func(req *http.Request) (*http.Response, error) {
		rng := req.Header.Get("Range")
		mu.Lock()
		ranges = append(ranges, rng)
		mu.Unlock()
		resp, err := transport.RoundTrip(req)
		if err == nil && rng == span {
			// Hold the span after its first block until the other range
			// has been read, so that range arrives while it is open.
			resp.Body = &heldAfter{ReadCloser: resp.Body, ctx: req.Context(), n: testBlock, open: open}
		}
		return resp, err
	})
	r.eng.hc = &client
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	rc := src.(core.ConcurrentRangeReaderAt)
	if _, err := rc.ReadAtConcurrentContext(ctx, make([]byte, 1), seek); err != nil {
		t.Fatal(err)
	}
	other, endOther := context.WithCancel(ctx)
	if _, err := rc.ReadAtConcurrentContext(other, make([]byte, 4<<10), 0); err != nil {
		t.Fatal(err)
	}
	endOther()
	close(open)
	buf := make([]byte, 1<<20)
	for off := int64(seek); off < size; off += int64(len(buf)) {
		n, err := rc.ReadAtConcurrentContext(ctx, buf, off)
		if err != nil && err != io.EOF {
			t.Fatalf("read at %d: %v", off, err)
		}
		if !bytes.Equal(buf[:n], r.media.data[off:off+int64(n)]) {
			t.Fatalf("content differs at %d", off)
		}
	}
	mu.Lock()
	got := slices.Clone(ranges)
	mu.Unlock()
	t.Log(got)
	if !slices.Contains(got, span) {
		t.Fatalf("ranges %v, want %s", got, span)
	}
	for _, rng := range got {
		var start int64
		if _, err := fmt.Sscanf(rng, "bytes=%d-", &start); err != nil {
			t.Fatalf("range %q: %v", rng, err)
		}
		if start >= seek && rng != span {
			t.Fatalf("ranges %v: the open response asked again after the other range", got)
		}
	}
}

// countedBody records how many body bytes a request delivered.
type countedBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(int64(n))
	return n, err
}

// A scrub: the player leaves a seek before its span has arrived. The next
// seek cancels the span's request, the next one starts at once, and no
// block is fetched twice: going back to the first position reads what
// arrived there from the cache.
func TestAbandonedSeekSpanIsCancelledAndNotFetchedTwice(t *testing.T) {
	// The second position is past the first span (64 MiB), so it needs a
	// request of its own.
	const size, first, second = 96 << 20, 4 << 20, 80 << 20
	r := newEngineRig(t, size, -1)
	payload, err := DecodePayload(r.pl)
	if err != nil {
		t.Fatal(err)
	}
	r.eng.spans.record(urlHost(payload.URL), r.eng.now(), 1200*time.Millisecond, 160*time.Millisecond, 8<<20)
	type request struct {
		rng       string
		start     int64
		delivered atomic.Int64
		ended     chan struct{}
	}
	var mu sync.Mutex
	var reqs []*request
	hold := make(chan struct{}) // closed at the end of the test
	defer close(hold)
	client := *r.eng.hc
	transport := client.Transport
	client.Transport = deliveryTransport(func(req *http.Request) (*http.Response, error) {
		q := &request{rng: req.Header.Get("Range"), ended: make(chan struct{})}
		fmt.Sscanf(q.rng, "bytes=%d-", &q.start)
		mu.Lock()
		reqs = append(reqs, q)
		mu.Unlock()
		context.AfterFunc(req.Context(), func() { close(q.ended) })
		resp, err := transport.RoundTrip(req)
		if err == nil {
			// Every response stalls after four blocks, as a slow CDN
			// does, so the first span is still open at the next seek.
			resp.Body = &countedBody{ReadCloser: &heldAfter{ReadCloser: resp.Body, ctx: req.Context(), n: 4 * testBlock, open: hold}, n: &q.delivered}
		}
		return resp, err
	})
	r.eng.hc = &client
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	rc := src.(core.ConcurrentRangeReaderAt)
	read := func(off int64) {
		t.Helper()
		resp, end := context.WithCancel(ctx)
		defer end() // the player leaves this position
		buf := make([]byte, testBlock)
		if _, err := rc.ReadAtConcurrentContext(resp, buf, off); err != nil {
			mu.Lock()
			var seen []string
			for _, q := range reqs {
				seen = append(seen, fmt.Sprintf("%s:%d", q.rng, q.delivered.Load()))
			}
			mu.Unlock()
			t.Fatalf("read at %d: %v (requests %v)", off, err, seen)
		}
		if !bytes.Equal(buf, r.media.data[off:off+testBlock]) {
			t.Fatalf("content differs at %d", off)
		}
	}
	read(first)
	mu.Lock()
	var span *request
	for _, q := range reqs {
		if q.start == first {
			span = q
		}
	}
	mu.Unlock()
	if span == nil {
		t.Fatalf("no request at %d", first)
	}
	read(second)
	select {
	case <-span.ended:
	case <-time.After(2 * time.Second):
		t.Fatalf("the abandoned seek's request %s is still open after the next seek", span.rng)
	}
	mu.Lock()
	before := len(reqs)
	mu.Unlock()
	read(first)
	// Quiesce: close the source and wait for every run to end before
	// reading what the CDN delivered and what the engine charged.
	src.Close()
	f := src.(*httpSource).f
	waitFor(t, "runs ended", func() bool {
		f.bmu.Lock()
		defer f.bmu.Unlock()
		return f.runCount == 0 && len(f.flights) == 0
	})
	mu.Lock()
	got := slices.Clone(reqs)
	mu.Unlock()
	for _, q := range got[before:] {
		if q.start <= first {
			t.Fatalf("going back asked for %s again", q.rng)
		}
	}
	if n := slices.IndexFunc(got, func(q *request) bool { return q.rng == span.rng }); n < 0 ||
		slices.IndexFunc(got[n+1:], func(q *request) bool { return q.rng == span.rng }) >= 0 {
		t.Fatalf("the span %s was not asked for exactly once", span.rng)
	}
	// No block is charged twice: the engine counts no more blocks than
	// the distinct whole blocks the CDN delivered.
	whole := map[int64]bool{}
	var ranges []string
	for _, q := range got {
		n := q.delivered.Load()
		ranges = append(ranges, fmt.Sprintf("%s:%d", q.rng, n))
		for idx := (q.start + testBlock - 1) / testBlock; (idx+1)*testBlock <= q.start+n; idx++ {
			whole[idx] = true
		}
	}
	if fetched := r.eng.Stats().BlocksFetched; fetched > int64(len(whole)) {
		t.Fatalf("%d blocks charged for %d distinct blocks delivered (%v)", fetched, len(whole), ranges)
	}
	t.Log(ranges)
}

// AllDebrid answers a media request over its limit with 204. A seek on a
// slow host still gets the pause as before: one request, a rate-limit
// error until Retry-After, then the read succeeds.
func TestSeekSpanKeepsAllDebridNoContentPause(t *testing.T) {
	const size, seek = 16 << 20, 4 << 20
	r := newEngineRigWithProvider(t, size, -1, config.DebridAllDebrid)
	clock := &testClock{t: time.Now()}
	r.eng.now = clock.now
	var calls atomic.Int64
	var mu sync.Mutex
	var ranges []string
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		ranges = append(ranges, req.Header.Get("Range"))
		mu.Unlock()
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		r.media.serve(w, req)
	}))
	defer cdn.Close()
	p, err := DecodePayload(r.pl)
	if err != nil {
		t.Fatal(err)
	}
	p.URL = cdn.URL + "/m/" + p.Provider
	r.eng.spans.record(urlHost(p.URL), r.eng.now(), 1200*time.Millisecond, 160*time.Millisecond, 8<<20)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src, err := r.eng.Open(ctx, r.rel.ID, p.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	rc := src.(core.ConcurrentRangeReaderAt)
	for range 3 {
		resp, end := context.WithCancel(ctx)
		_, err = rc.ReadAtConcurrentContext(resp, make([]byte, 4096), seek)
		end()
		if !errors.Is(err, core.ErrSourceUnavailable) || !errors.Is(err, ErrRateLimited) || errors.Is(err, core.ErrArticleMissing) {
			t.Fatalf("rate limit classification: %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("pause made %d upstream requests", calls.Load())
	}
	f := src.(*httpSource).f
	waitFor(t, "rate-limited range completed", func() bool {
		f.bmu.Lock()
		defer f.bmu.Unlock()
		return len(f.flights) == 0
	})
	clock.add(61 * time.Second)
	buf := make([]byte, 1<<20)
	if _, err := rc.ReadAtConcurrentContext(ctx, buf, seek); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, r.media.data[seek:seek+len(buf)]) {
		t.Fatal("content differs after the pause")
	}
	mu.Lock()
	t.Log(ranges)
	mu.Unlock()
}

// A host or proxy that serves ranges only up to some size answers a longer
// request with the first part of it (a shorter 206). The seek's long request
// then falls back to the first request it would have made before, and the
// host is not asked for more than it served again while its sample lasts.
func TestSeekSpanFallsBackOnClippedRange(t *testing.T) {
	const size, seek, again, clip = 96 << 20, 4 << 20, 80 << 20, 8 << 20
	r := newEngineRig(t, size, -1)
	payload, err := DecodePayload(r.pl)
	if err != nil {
		t.Fatal(err)
	}
	r.eng.spans.record(urlHost(payload.URL), r.eng.now(), 1200*time.Millisecond, 160*time.Millisecond, 8<<20)
	var mu sync.Mutex
	var ranges []string
	var clipped int
	client := *r.eng.hc
	transport := client.Transport
	client.Transport = deliveryTransport(func(req *http.Request) (*http.Response, error) {
		rng := req.Header.Get("Range")
		var start, end int64
		fmt.Sscanf(rng, "bytes=%d-%d", &start, &end)
		mu.Lock()
		ranges = append(ranges, rng)
		if end-start+1 > clip {
			clipped++
			req = req.Clone(req.Context())
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, start+clip-1))
		}
		mu.Unlock()
		return transport.RoundTrip(req)
	})
	r.eng.hc = &client
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	rc := src.(core.ConcurrentRangeReaderAt)
	read := func(off int64) {
		t.Helper()
		resp, end := context.WithCancel(ctx)
		defer end()
		buf := make([]byte, 1<<20)
		if _, err := rc.ReadAtConcurrentContext(resp, buf, off); err != nil {
			mu.Lock()
			defer mu.Unlock()
			t.Fatalf("read at %d: %v (ranges %v)", off, err, ranges)
		}
		if !bytes.Equal(buf, r.media.data[off:off+int64(len(buf))]) {
			t.Fatalf("content differs at %d", off)
		}
	}
	read(seek)
	mu.Lock()
	first := len(ranges)
	n := clipped
	mu.Unlock()
	if n != 1 {
		t.Fatalf("%d requests clipped at the first seek, want 1", n)
	}
	read(again)
	mu.Lock()
	defer mu.Unlock()
	t.Log(ranges)
	if clipped != 1 {
		t.Fatalf("the host was asked for more than it serves again: %v", ranges[first:])
	}
	var asked bool
	for _, rng := range ranges[first:] {
		var start, end int64
		fmt.Sscanf(rng, "bytes=%d-%d", &start, &end)
		if start == again {
			asked = true
			if end-start+1 <= freshRunBlocks*testBlock {
				t.Fatalf("the next seek asked for %s, not the size the host serves", rng)
			}
		}
	}
	if !asked {
		t.Fatalf("no request at the next seek: %v", ranges[first:])
	}
}

// The seek's request ends when the viewer seeks again or the stream
// closes, as read-ahead for the same bytes does. A response that ends
// while its seek is current does not end it.
func TestSeekSpanRunsUntilSeekOrClose(t *testing.T) {
	const size, seek = 32 << 20, 4 << 20
	r := newEngineRig(t, size, -1)
	payload, err := DecodePayload(r.pl)
	if err != nil {
		t.Fatal(err)
	}
	r.eng.spans.record(urlHost(payload.URL), r.eng.now(), 1200*time.Millisecond, 160*time.Millisecond, 8<<20)
	span := fmt.Sprintf("bytes=%d-%d", seek, size-1)
	ended := make(chan struct{})
	hold := make(chan struct{})
	defer close(hold)
	client := *r.eng.hc
	transport := client.Transport
	client.Transport = deliveryTransport(func(req *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(req)
		if err == nil && req.Header.Get("Range") == span {
			context.AfterFunc(req.Context(), func() { close(ended) })
			resp.Body = &heldAfter{ReadCloser: resp.Body, ctx: req.Context(), n: testBlock, open: hold}
		}
		return resp, err
	})
	r.eng.hc = &client
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	rc := src.(core.ConcurrentRangeReaderAt)
	resp, end := context.WithCancel(ctx)
	if _, err := rc.ReadAtConcurrentContext(resp, make([]byte, 1), seek); err != nil {
		t.Fatal(err)
	}
	end() // the player closes the response without seeking
	select {
	case <-ended:
		t.Fatal("the span ended with its response while its seek is current")
	case <-time.After(300 * time.Millisecond):
	}
	src.Close()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the span is still open after the stream closed")
	}
}

// On a host capped at one connection, a span kept by its seek after a
// probe holds that connection. The next seek elsewhere ends it and gets the
// connection without waiting for the span.
func TestSeekAfterProbeKeptSpanIsNotDelayed(t *testing.T) {
	const size, first, second = 96 << 20, 4 << 20, 80 << 20
	r := newEngineRig(t, size, -1)
	// The gate and the transports share this cap; one connection to the host.
	r.eng.limit.mu.Lock()
	r.eng.limit.limit = 1
	r.eng.limit.mu.Unlock()
	payload, err := DecodePayload(r.pl)
	if err != nil {
		t.Fatal(err)
	}
	r.eng.spans.record(urlHost(payload.URL), r.eng.now(), 1200*time.Millisecond, 160*time.Millisecond, 8<<20)
	hold := make(chan struct{})
	defer close(hold)
	var spanEnded atomic.Value
	var spanRange atomic.Value
	client := *r.eng.hc
	transport := client.Transport
	client.Transport = deliveryTransport(func(req *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(req)
		if err == nil && strings.HasPrefix(req.Header.Get("Range"), fmt.Sprintf("bytes=%d-", first)) {
			spanRange.Store(req.Header.Get("Range"))
			context.AfterFunc(req.Context(), func() { spanEnded.Store(time.Now()) })
			resp.Body = &heldAfter{ReadCloser: resp.Body, ctx: req.Context(), n: testBlock, open: hold}
		}
		return resp, err
	})
	r.eng.hc = &client
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	rc := src.(core.ConcurrentRangeReaderAt)
	probe, endProbe := context.WithCancel(ctx)
	if _, err := rc.ReadAtConcurrentContext(probe, make([]byte, 1), first); err != nil {
		t.Fatal(err)
	}
	endProbe()
	if rng, _ := spanRange.Load().(string); rng != fmt.Sprintf("bytes=%d-%d", first, first+maxAdaptiveSpan-1) {
		t.Fatalf("the probe's request was %q, not the span", rng)
	}
	resp, end := context.WithCancel(ctx)
	defer end()
	began := time.Now()
	buf := make([]byte, testBlock)
	if _, err := rc.ReadAtConcurrentContext(resp, buf, second); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > time.Second {
		t.Fatalf("the next seek took %v", took)
	}
	if !bytes.Equal(buf, r.media.data[second:second+testBlock]) {
		t.Fatal("content differs")
	}
	if spanEnded.Load() == nil {
		t.Fatal("the probe-kept span is still open after the next seek")
	}
}

// droppedAfter ends a body with an error after n bytes, as a CDN that drops
// the connection mid-body.
type droppedAfter struct {
	io.ReadCloser
	n int64
}

func (b *droppedAfter) Read(p []byte) (int, error) {
	if b.n <= 0 {
		return 0, errors.New("connection dropped")
	}
	n, err := b.ReadCloser.Read(p[:min(int64(len(p)), b.n)])
	b.n -= int64(n)
	return n, err
}

// A seek's long request whose body drops resumes from the first incomplete
// block. When the host clips that retry, the run falls back to the end of
// the first request a seek made before, and blocks already published are
// not fetched again. A drop past the old size ends the run there.
func TestSeekSpanFallsBackOnClippedRetry(t *testing.T) {
	for _, drop := range []int64{2<<20 + 100, 3<<20 + 100} {
		t.Run(fmt.Sprint(drop), func(t *testing.T) { clippedRetry(t, drop) })
	}
}

func clippedRetry(t *testing.T, drop int64) {
	const size, seek, clip = 96 << 20, 4 << 20, 8 << 20
	const spanEnd = seek + maxAdaptiveSpan - 1
	r := newEngineRig(t, size, -1)
	payload, err := DecodePayload(r.pl)
	if err != nil {
		t.Fatal(err)
	}
	r.eng.spans.record(urlHost(payload.URL), r.eng.now(), 1200*time.Millisecond, 160*time.Millisecond, 8<<20)
	log := &clipLog{}
	client := *r.eng.hc
	transport := client.Transport
	client.Transport = deliveryTransport(func(req *http.Request) (*http.Response, error) {
		q := clipRequest{}
		fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &q.start, &q.end)
		q.mode, _ = req.Context().Value(fetchModeKey{}).(fetchMode)
		firstSpan := q.mode == fetchUrgent && q.start == seek && q.end == spanEnd
		if !firstSpan && q.end-q.start+1 > clip {
			q.clipped = true
			req = req.Clone(req.Context())
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", q.start, q.start+clip-1))
		}
		log.mu.Lock()
		log.reqs = append(log.reqs, q)
		log.mu.Unlock()
		resp, err := transport.RoundTrip(req)
		if err == nil && firstSpan {
			resp.Body = &droppedAfter{ReadCloser: resp.Body, n: drop}
		}
		return resp, err
	})
	r.eng.hc = &client
	ctx, cancel := newSeekEpoch(t.Context())
	defer cancel()
	src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	// The run publishes blocks faster than this read takes them; with the
	// per-file memory LRU (24 blocks of 64 KiB here) it could drop one first,
	// and the read would fetch it again. Hold every block of the run so the
	// check below sees only requests the run itself makes.
	s := src.(*httpSource)
	f := s.f
	f.bmu.Lock()
	f.mem = lru.New(lru.Options[int64, []byte]{MaxEntries: 1024})
	f.bmu.Unlock()
	buf := make([]byte, 3<<20)
	if _, err := s.ReadAtConcurrentContext(ctx, buf, seek); err != nil {
		t.Fatalf("read: %v (requests %v)", err, log.snapshot())
	}
	if !bytes.Equal(buf, r.media.data[seek:seek+len(buf)]) {
		t.Fatal("content differs")
	}
	// A drop past the demanded blocks can happen after the read returns.
	// Join the foreground request and the read-ahead it started before
	// inspecting the complete request log.
	ctx.Value(seekRunsKey{}).(*seekRuns).wait()
	s.raCtx.Value(seekRunsKey{}).(*seekRuns).wait()
	resume := seek + drop/testBlock*testBlock
	// The seek requests the full span, retries from the first incomplete
	// block, and falls back only if the ordinary request still needs bytes.
	want := []clipRequest{
		{start: seek, end: spanEnd, mode: fetchUrgent},
		{start: resume, end: spanEnd, mode: fetchUrgent, clipped: true},
	}
	if end := seek + int64(len(buf)); resume < end {
		want = append(want, clipRequest{start: resume, end: end - 1, mode: fetchUrgent})
	}
	seen := log.snapshot()
	var demand []clipRequest
	for _, q := range seen {
		if q.mode == fetchUrgent {
			demand = append(demand, q)
			continue
		}
		if q.start >= seek && q.start < resume {
			t.Fatalf("published blocks were fetched again: %v", seen)
		}
		// Read-ahead outside the original span can start before the clip
		// is known. A gap inside it only opens after the seek learns the clip.
		if q.mode == fetchReadAhead && q.clipped && q.start <= spanEnd {
			t.Fatalf("read-ahead exceeded the learned clip inside the seek span: %v", seen)
		}
	}
	if !slices.Equal(demand, want) {
		t.Fatalf("seek requests = %v, want %v (all requests %v)", demand, want, seen)
	}
	next := make([]byte, 1<<20)
	if _, err := s.ReadAtConcurrentContext(ctx, next, seek+int64(len(buf))); err != nil {
		t.Fatalf("read after the run: %v", err)
	}
	if !bytes.Equal(next, r.media.data[seek+len(buf):seek+len(buf)+len(next)]) {
		t.Fatal("content differs after the run")
	}
}

func countOf(list []string, s string) int {
	n := 0
	for _, v := range list {
		if v == s {
			n++
		}
	}
	return n
}

// Left at the default setting, read-ahead on a slow-start host asks for the
// host's span again (up to 64 MiB), as before the largest range request
// capped it; an owner's setting still caps it.
func TestDefaultSettingReadAheadUsesSpan(t *testing.T) {
	const size = 160 << 20
	for _, tc := range []struct {
		name    string
		chunk   int64
		longest int64
	}{
		{"default setting", 0, maxAdaptiveSpan},
		{"owner set 8 MiB", 8 << 20, 8 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			// A proxy that never clips: every range is served whole.
			rc, r, log := newClipRig(t, size, size, 0, nil)
			cfg := r.svc.Config()
			cfg.ChunkBytes = tc.chunk
			r.svc.UpdateConfig(cfg)
			readSequential(t, ctx, rc, r, 1<<20, size/2, log)
			var longest int64
			for _, q := range log.snapshot() {
				if q.mode == fetchReadAhead {
					longest = max(longest, q.end-q.start+1)
				}
			}
			if longest != tc.longest {
				t.Fatalf("longest read-ahead request %d bytes, want %d: %v", longest, tc.longest, log.snapshot())
			}
		})
	}
}
