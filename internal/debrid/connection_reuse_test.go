package debrid

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/testutil/perfbudget"
)

func openReuseSource(t *testing.T, size int) (*harness, *httpSource) {
	t.Helper()
	h := newHarness(t, size, "realdebrid")
	h.cacheEverywhere(testHash)
	raw, err := h.svc.Acquire(t.Context(), torrentRelease("reuse"))
	if err != nil {
		t.Fatal(err)
	}
	e := newFixtureEngine(h.svc, EngineOptions{HedgeDelay: -1, Logger: h.svc.log})
	t.Cleanup(func() { e.Close() })
	src, err := e.Open(t.Context(), "reuse", raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { src.Close() })
	return h, src.(*httpSource)
}

// readResponse reads [off, end) the way the playback layer serves one HTTP
// response: many small calls that share the response's context.
func readResponse(t *testing.T, ctx context.Context, h *harness, s *httpSource, off, end int64) {
	t.Helper()
	buf := make([]byte, 64<<10)
	for off < end {
		p := buf[:min(int64(len(buf)), end-off)]
		n, err := s.ReadAtConcurrentContext(ctx, p, off)
		if err != nil && err != io.EOF || n != len(p) || !bytes.Equal(p, h.media.data[off:off+int64(n)]) {
			t.Fatalf("read at %d: n=%d err=%v", off, n, err)
		}
		off += int64(n)
	}
}

// Playback reads ride a few keep-alive connections. A new TCP and TLS
// handshake per range costs round trips on every chunk, and one dropped SYN
// adds a full second.
func TestPlaybackResponsesReuseMediaConnections(t *testing.T) {
	for _, tc := range []struct {
		name   string
		direct bool
	}{{"relay", false}, {"direct range", true}} {
		t.Run(tc.name, func(t *testing.T) {
			const size, span = 48 << 20, 8 << 20
			h, s := openReuseSource(t, size)
			h.media.pace = 2 * time.Millisecond // bodies outlast one small read
			for off := int64(0); off < size; off += span {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				done := func() {}
				if tc.direct {
					ctx, done = s.WithDirectRange(ctx, off, span)
				}
				readResponse(t, ctx, h, s, off, off+span)
				done()
				cancel()
			}
			conns, reqs := h.media.conns.Load(), h.media.requests.Load()
			t.Logf("requests=%d connections=%d", reqs, conns)
			if reqs < 8 {
				t.Fatalf("only %d requests: the read pattern did not exercise reuse", reqs)
			}
			if conns > defaultHostConnections {
				perfbudget.Exceeded(t, "%d connections for %d range requests, want at most %d", conns, reqs, defaultHostConnections)
			}
		})
	}
}

// A pooled connection the host has dropped is replaced without failing the
// read that finds it dead.
func TestPlaybackReplacesDeadMediaConnection(t *testing.T) {
	const size = 24 << 20
	h, s := openReuseSource(t, size)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	readResponse(t, ctx, h, s, 0, 4<<20)
	before := h.media.conns.Load()
	h.media.CloseClientConnections()
	readResponse(t, ctx, h, s, 4<<20, size)
	if after := h.media.conns.Load(); after <= before {
		t.Fatalf("connections = %d before and %d after the host dropped them all", before, after)
	}
}

// A response's run outlives each small read, but not the response or the
// source it reads.
func TestResponseRunEndsWithItsOwner(t *testing.T) {
	for _, owner := range []string{"response", "source"} {
		t.Run(owner, func(t *testing.T) {
			h, s := openReuseSource(t, 24<<20)
			s.SetPlaybackPaused(true) // no read-ahead: only the response's run
			idle := func(want bool) bool {
				for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
					if (h.media.inflight.Load() == 0) == want {
						return true
					}
				}
				return false
			}
			if !idle(true) {
				t.Fatal("opening the source left a request running")
			}
			const start = 8 << 20
			h.media.stallEvery.Store(defaultBlockSize) // one block, then silence
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// Ask past the first block so the run covers more than it.
			errc := make(chan error, 1)
			go func() {
				_, err := s.ReadAtConcurrentContext(ctx, make([]byte, 2*defaultBlockSize), start)
				errc <- err
			}()
			if !idle(false) {
				t.Fatal("no run started")
			}
			if owner == "response" {
				cancel()
			} else {
				s.Close()
			}
			if err := <-errc; err == nil {
				t.Fatal("a stalled read succeeded")
			}
			if !idle(true) {
				t.Fatalf("the run is still open after its %s ended", owner)
			}
		})
	}
}
