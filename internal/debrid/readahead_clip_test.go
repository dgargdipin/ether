package debrid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

// clipRequest is one range request as the clipping proxy saw it.
type clipRequest struct {
	start, end int64
	mode       fetchMode
	clipped    bool
}

func (q clipRequest) String() string {
	c := ""
	if q.clipped {
		c = " clipped"
	}
	return fmt.Sprintf("%s %d-%d%s", q.mode, q.start, q.end, c)
}

type clipLog struct {
	mu    sync.Mutex
	reqs  []clipRequest
	limit int64 // the proxy's clip
	then  int64 // when set, the clip after the first clipped answer
}

func (l *clipLog) snapshot() []clipRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.reqs)
}

// newClipRig opens a release, reads its first MiB, and records a slow start
// for its host. The host sits behind a
// proxy that serves at most clip bytes of any range, as some hosts and
// proxies do. When drop is set, the first request longer than clip passes
// whole but its body ends with an error after drop bytes. hold, when set,
// holds the first long request until it is closed.
func newClipRig(t *testing.T, size, clip, drop int64, hold <-chan struct{}) (core.ConcurrentRangeReaderAt, *engineRig, *clipLog) {
	t.Helper()
	r := newEngineRig(t, int(size), -1)
	payload, err := DecodePayload(r.pl)
	if err != nil {
		t.Fatal(err)
	}
	log := &clipLog{limit: clip}
	var long bool
	client := *r.eng.hc
	transport := client.Transport
	client.Transport = deliveryTransport(func(req *http.Request) (*http.Response, error) {
		q := clipRequest{}
		fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &q.start, &q.end)
		q.mode, _ = req.Context().Value(fetchModeKey{}).(fetchMode)
		log.mu.Lock()
		clip := log.limit
		first := !long && q.end-q.start+1 > clip
		long = long || first
		passWhole := first && (drop > 0 || hold != nil)
		if q.end-q.start+1 > clip && !passWhole {
			q.clipped = true
			req = req.Clone(req.Context())
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", q.start, q.start+clip-1))
			if log.then > 0 {
				log.limit, log.then = log.then, 0
			}
		}
		log.reqs = append(log.reqs, q)
		log.mu.Unlock()
		if passWhole && hold != nil {
			select {
			case <-hold:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			req = req.Clone(req.Context())
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", q.start, q.start+clip-1))
		}
		resp, err := transport.RoundTrip(req)
		if err == nil && passWhole && drop > 0 {
			resp.Body = &droppedAfter{ReadCloser: resp.Body, n: drop}
		}
		return resp, err
	})
	r.eng.hc = &client
	src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { src.Close() })
	// Read-ahead publishes far more than the per-file memory cache holds
	// (24 blocks of 64 KiB here); hold every block, so a request for a
	// published block means the engine asked for it again.
	f := src.(*httpSource).f
	f.bmu.Lock()
	f.mem = lru.New(lru.Options[int64, []byte]{MaxEntries: 4096})
	f.bmu.Unlock()
	// The opening read finds no sample and starts small; the host's slow
	// start is then known (1.2 s at 80 MiB/s: a 64 MiB span), as after a
	// cold start on such a host.
	rc := src.(core.ConcurrentRangeReaderAt)
	buf := make([]byte, 1<<20)
	if _, err := rc.ReadAtConcurrentContext(t.Context(), buf, 0); err != nil {
		t.Fatal(err)
	}
	// Let the opening runs finish first: each one records its own (fast)
	// sample for the local host.
	waitFor(t, "the opening runs", func() bool {
		f.bmu.Lock()
		defer f.bmu.Unlock()
		return f.runCount == 0
	})
	r.eng.spans.record(urlHost(payload.URL), r.eng.now(), 1200*time.Millisecond, 100*time.Millisecond, 8<<20)
	return rc, r, log
}

func readSequential(t *testing.T, ctx context.Context, rc core.ConcurrentRangeReaderAt, r *engineRig, from, to int64, log *clipLog) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for off := from; off < to; off += int64(len(buf)) {
		n, err := rc.ReadAtConcurrentContext(ctx, buf, off)
		if err != nil {
			t.Fatalf("read at %d: %v (requests %v)", off, err, log.snapshot())
		}
		if !bytes.Equal(buf[:n], r.media.data[off:off+int64(n)]) {
			t.Fatalf("content differs at %d", off)
		}
	}
}

// Playback from the start on a slow-start host behind a proxy that clips
// long ranges keeps playing: read-ahead's long request falls back within
// what the host served, and later read-ahead on that host asks no more.
func TestReadAheadSpanFallsBackOnClippedRange(t *testing.T) {
	const size = 128 << 20
	for _, clip := range []int64{8 << 20, 16 << 20} {
		t.Run(fmt.Sprintf("clip %d MiB", clip>>20), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			rc, r, log := newClipRig(t, size, clip, 0, nil)
			readSequential(t, ctx, rc, r, 0, 32<<20, log)
			first := log.snapshot()
			k := slices.IndexFunc(first, func(q clipRequest) bool { return q.clipped && q.mode == fetchReadAhead })
			if k < 0 {
				t.Fatalf("no read-ahead request was clipped: %v", first)
			}
			// One clipped request and one retry within the plain limit.
			var again []clipRequest
			for _, q := range first[k+1:] {
				if q.start == first[k].start {
					again = append(again, q)
				}
			}
			if len(again) != 1 || again[0].clipped || again[0].end-again[0].start+1 > min(clip, 8<<20) {
				t.Fatalf("the clipped span was asked again as %v: %v", again, first)
			}
			// The host is still slow to start; its clip stays with the sample.
			payload, _ := DecodePayload(r.pl)
			r.eng.spans.record(urlHost(payload.URL), r.eng.now(), 1200*time.Millisecond, 100*time.Millisecond, 8<<20)
			readSequential(t, ctx, rc, r, 32<<20, 96<<20, log)
			for _, q := range log.snapshot()[len(first):] {
				if q.end-q.start+1 > min(clip, 8<<20) {
					t.Fatalf("read-ahead asked for more than the host serves or the plain limit after a clip: %v", log.snapshot()[len(first):])
				}
			}
		})
	}
}

// A read-ahead span whose body drops resumes from the first incomplete
// block; when that retry is clipped, the run falls back within what the
// host served and the plain limit, and blocks already published are not
// fetched again. A drop past the plain limit ends the run there.
func TestReadAheadSpanFallsBackOnClippedRetry(t *testing.T) {
	for _, drop := range []int64{2<<20 + 100, 10<<20 + 100} {
		t.Run(fmt.Sprint(drop), func(t *testing.T) { readAheadClippedRetry(t, drop) })
	}
}

func readAheadClippedRetry(t *testing.T, drop int64) {
	const size, clip = 128 << 20, 8 << 20
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	rc, r, log := newClipRig(t, size, clip, drop, nil)
	readSequential(t, ctx, rc, r, 0, 48<<20, log)
	reqs := log.snapshot()
	i := slices.IndexFunc(reqs, func(q clipRequest) bool { return q.end-q.start+1 > clip && !q.clipped })
	if i < 0 || reqs[i].mode != fetchReadAhead {
		t.Fatalf("no whole read-ahead span: %v", reqs)
	}
	span := reqs[i]
	resume := span.start + drop/testBlock*testBlock
	var retried bool
	for _, q := range reqs[i+1:] {
		if q.start >= span.start && q.start < resume {
			t.Fatalf("published blocks were fetched again: %v", reqs)
		}
		if q.start == resume && q.clipped {
			retried = true
		}
	}
	if !retried {
		t.Fatalf("no clipped retry at %d: %v", resume, reqs)
	}
}

// A reader waiting on a block of a read-ahead span past what the host
// serves gets the right bytes once the span falls back.
func TestReadAheadSpanFallbackServesWaitingReader(t *testing.T) {
	const size, clip = 128 << 20, 8 << 20
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	hold := make(chan struct{})
	rc, r, log := newClipRig(t, size, clip, 0, hold)
	readSequential(t, ctx, rc, r, 1<<20, 2<<20, log)
	var span clipRequest
	waitFor(t, "the read-ahead span", func() bool {
		for _, q := range log.snapshot() {
			if q.end-q.start+1 > clip && q.mode == fetchReadAhead {
				span = q
				return true
			}
		}
		return false
	})
	// Past what the host will serve of the span, inside the span's flights.
	off := span.start + clip + 2<<20
	got := make(chan error, 1)
	go func() {
		b := make([]byte, 1<<20)
		_, err := rc.ReadAtConcurrentContext(ctx, b, off)
		if err == nil && !bytes.Equal(b, r.media.data[off:off+int64(len(b))]) {
			err = fmt.Errorf("content differs at %d", off)
		}
		got <- err
	}()
	// Release the span once the reader waits on its flight.
	f := rc.(*httpSource).f
	waitFor(t, "the reader on the span's flight", func() bool {
		f.bmu.Lock()
		defer f.bmu.Unlock()
		fl := f.flights[off/testBlock]
		return fl != nil && fl.demand.Load()
	})
	close(hold)
	if err := <-got; err != nil {
		t.Fatalf("waiting reader: %v (requests %v)", err, log.snapshot())
	}
}

// A shorter answer that starts elsewhere or reports another file size is
// not a clip: the read fails, as before.
func TestSpanShortAnswerKeepsRangeChecks(t *testing.T) {
	const size, seek, clip = 96 << 20, 4 << 20, 8 << 20
	for _, tc := range []struct {
		name  string
		shift int64 // served range starts this far past the asked start
		total int64 // reported file size, 0 for the real one
	}{
		{"starts elsewhere", testBlock, 0},
		{"another file size", 0, size + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newEngineRig(t, size, -1)
			payload, err := DecodePayload(r.pl)
			if err != nil {
				t.Fatal(err)
			}
			r.eng.spans.record(urlHost(payload.URL), r.eng.now(), 1200*time.Millisecond, 160*time.Millisecond, 8<<20)
			client := *r.eng.hc
			transport := client.Transport
			client.Transport = deliveryTransport(func(req *http.Request) (*http.Response, error) {
				var start, end int64
				fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &start, &end)
				if end-start+1 <= clip {
					return transport.RoundTrip(req)
				}
				req = req.Clone(req.Context())
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start+tc.shift, start+tc.shift+clip-1))
				resp, err := transport.RoundTrip(req)
				if err == nil && tc.total > 0 {
					resp.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+clip-1, tc.total))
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
			buf := make([]byte, 1<<20)
			_, err = src.(core.ConcurrentRangeReaderAt).ReadAtConcurrentContext(ctx, buf, seek)
			if err == nil {
				if !bytes.Equal(buf, r.media.data[seek:seek+len(buf)]) {
					t.Fatal("the read returned bytes from the wrong answer")
				}
				t.Fatal("the read succeeded on an answer that fails the range checks")
			}
		})
	}
}

// When a read-ahead span is clipped, the next clip's worth is asked for at
// once, not when playback reaches the end of what was served.
func TestReadAheadSpanClipAsksNextAtOnce(t *testing.T) {
	const size, clip = 128 << 20, 8 << 20
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	rc, r, log := newClipRig(t, size, clip, 0, nil)
	readSequential(t, ctx, rc, r, 1<<20, 2<<20, log)
	var span clipRequest
	waitFor(t, "a clipped read-ahead span", func() bool {
		for _, q := range log.snapshot() {
			if q.clipped && q.mode == fetchReadAhead {
				span = q
				return true
			}
		}
		return false
	})
	// The reader stays at 2 MiB, short of the served end.
	served := span.start + clip/testBlock*testBlock
	waitFor(t, "the next request after the clip", func() bool {
		return slices.ContainsFunc(log.snapshot(), func(q clipRequest) bool {
			return q.start == served && q.mode == fetchReadAhead && q.end-q.start+1 <= clip
		})
	})
}

// A host whose clip shrinks (16 MiB, then 8 MiB) still plays: the retry and
// every later request are within the plain limit, so the fallback never
// meets a second clip.
func TestReadAheadSpanVariableClip(t *testing.T) {
	const size = 128 << 20
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	rc, r, log := newClipRig(t, size, 16<<20, 0, nil)
	log.mu.Lock()
	log.then = 8 << 20
	log.mu.Unlock()
	readSequential(t, ctx, rc, r, 0, 64<<20, log)
	reqs := log.snapshot()
	if !slices.ContainsFunc(reqs, func(q clipRequest) bool { return q.clipped }) {
		t.Fatalf("no request was clipped: %v", reqs)
	}
	for _, q := range reqs {
		if q.clipped && q.end-q.start+1 <= 8<<20 {
			t.Fatalf("a request within the plain limit was clipped: %v", reqs)
		}
	}
}

// A hedged seek span whose primary answers with a clipped 206 while the
// hedge is in flight still reads the right bytes, with one clipped request,
// the hedge and one retry: whether the hedge is clipped too or fails.
func TestSeekSpanClipWithHedge(t *testing.T) {
	const size, seek, clip = 96 << 20, 4 << 20, 8 << 20
	for _, hedgeFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("hedge fails %v", hedgeFails), func(t *testing.T) {
			r := newEngineRig(t, size, 50*time.Millisecond)
			payload, err := DecodePayload(r.pl)
			if err != nil {
				t.Fatal(err)
			}
			r.eng.spans.record(urlHost(payload.URL), r.eng.now(), 1200*time.Millisecond, 160*time.Millisecond, 8<<20)
			var mu sync.Mutex
			var primary, hedge []string
			hedgeSent, primaryDone := make(chan struct{}), make(chan struct{})
			var hedgeOnce, primaryOnce sync.Once
			real := r.eng.hc.Transport
			leg := func(isHedge bool) deliveryTransport {
				return func(req *http.Request) (*http.Response, error) {
					rng := req.Header.Get("Range")
					var start, end int64
					fmt.Sscanf(rng, "bytes=%d-%d", &start, &end)
					mu.Lock()
					if isHedge {
						hedge = append(hedge, rng)
					} else {
						primary = append(primary, rng)
					}
					mu.Unlock()
					if end-start+1 <= clip {
						return real.RoundTrip(req)
					}
					if isHedge {
						hedgeOnce.Do(func() { close(hedgeSent) })
						<-primaryDone // the primary answers first
						if hedgeFails {
							return nil, errors.New("hedge connection reset")
						}
					} else {
						select { // the primary answers once the hedge is out
						case <-hedgeSent:
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
						defer primaryOnce.Do(func() { close(primaryDone) })
					}
					req = req.Clone(req.Context())
					req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, start+clip-1))
					return real.RoundTrip(req)
				}
			}
			r.eng.hc = &http.Client{Transport: leg(false)}
			r.eng.hedge = &http.Client{Transport: leg(true)}
			r.eng.hcReplay, r.eng.hedgeReplay = noRedirect(r.eng.hc), noRedirect(r.eng.hedge)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			buf := make([]byte, 1<<20)
			if _, err := src.(core.ConcurrentRangeReaderAt).ReadAtConcurrentContext(ctx, buf, seek); err != nil {
				mu.Lock()
				defer mu.Unlock()
				t.Fatalf("read: %v (primary %v, hedge %v)", err, primary, hedge)
			}
			if !bytes.Equal(buf, r.media.data[seek:seek+len(buf)]) {
				t.Fatal("content differs")
			}
			mu.Lock()
			defer mu.Unlock()
			at := fmt.Sprintf("bytes=%d-", seek)
			long := func(list []string) (n, short int) {
				for _, rng := range list {
					var start, end int64
					fmt.Sscanf(rng, "bytes=%d-%d", &start, &end)
					if strings.HasPrefix(rng, at) {
						if end-start+1 > clip {
							n++
						} else {
							short++
						}
					}
				}
				return n, short
			}
			pl, ps := long(primary)
			hl, hs := long(hedge)
			// One clipped request, its hedge, one retry (which may be hedged).
			if pl != 1 || hl != 1 || ps != 1 || hs > 1 {
				t.Fatalf("requests at the seek: primary %d long %d retry, hedge %d long %d retry: primary %v, hedge %v", pl, ps, hl, hs, primary, hedge)
			}
		})
	}
}
