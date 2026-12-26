package playback

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/articleprefix"
	"github.com/braedonsaunders/ether/internal/core"
)

// provisionalEngine hands out sources whose first read returns a few bytes
// early, with a confirmation the test controls.
type provisionalEngine struct {
	core.Engine
	source *provisionalSource
}

type provisionalSource struct {
	core.MediaSource
	early   int           // bytes ReadAtProvisional returns
	release chan struct{} // closed to let confirm return
	fail    error         // confirm's result
	restTo  int64         // end of the early bytes' article; confirm returns the rest
	calls   atomic.Int32
	reads   atomic.Int32 // every read of the source, early or not
}

func (s *provisionalSource) ReadAt(p []byte, off int64) (int, error) {
	s.reads.Add(1)
	return s.MediaSource.ReadAt(p, off)
}

func (e *provisionalEngine) Open(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	src, err := e.Engine.Open(ctx, id, nzb)
	if err != nil {
		return nil, err
	}
	e.source.MediaSource = src
	return e.source, nil
}

func (s *provisionalSource) ReadAtProvisional(ctx context.Context, p []byte, off int64) (int, func(context.Context) ([]byte, error), error) {
	s.calls.Add(1)
	n, err := s.ReadAt(p[:min(len(p), s.early)], off)
	return n, func(ctx context.Context) ([]byte, error) {
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if s.fail != nil || s.restTo <= off+int64(n) {
			return nil, s.fail
		}
		rest := make([]byte, s.restTo-off-int64(n))
		_, rerr := s.ReadAt(rest, off+int64(n))
		return rest, rerr
	}, err
}

// recordWriter is an io.Writer whose bytes the test can read while it runs.
type recordWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *recordWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *recordWriter) bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return bytes.Clone(w.buf.Bytes())
}

type copyResult struct {
	n          int64
	rerr, werr error
}

func startProvisionalCopy(t *testing.T, src *provisionalSource, ctx context.Context, length int64, background bool, grant *provisionalGrant) (*harness, *generation, *recordWriter, chan copyResult) {
	t.Helper()
	h := newHarness(t, []*fakeRelease{mkv("A", 1<<20, time.Minute)}, []string{"A"})
	h.m.deps.Engine = &provisionalEngine{Engine: h.engine, source: src}
	ps := h.prepare(owner, movieKey, "provisional")
	g := h.m.lookup(ps.ID).current()
	if grant != nil && grant.gen == nil {
		grant.gen = g // granted for the generation the copy reads
	}
	w := &recordWriter{}
	done := make(chan copyResult, 1)
	go func() {
		n, rerr, werr := h.m.copyRange(ctx, w, g, 1000, length, func(int) {}, background, grant)
		done <- copyResult{n, rerr, werr}
	}()
	return h, g, w, done
}

func waitWritten(t *testing.T, w *recordWriter, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for len(w.bytes()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("wrote %d bytes, want %d", len(w.bytes()), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func wantSource(t *testing.T, g *generation, off int64, got []byte) {
	t.Helper()
	want := make([]byte, len(got))
	if _, err := g.src.ReadAt(want, off); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("written bytes differ from the source")
	}
}

// The early bytes go out at once; nothing after them, and no end of the
// response, until they are confirmed. Early bytes that would complete the
// range wait for the confirmation too.
func TestCopyFromHoldsLaterBytesUntilProvisionalConfirm(t *testing.T) {
	for _, length := range []int64{64 << 10, 100, 60} {
		src := &provisionalSource{early: 100, release: make(chan struct{})}
		_, g, w, done := startProvisionalCopy(t, src, context.Background(), length, false, newProvisionalGrant(nil))
		early := 100
		if length <= 100 {
			early = 0
		}
		waitWritten(t, w, early)
		select {
		case r := <-done:
			t.Fatalf("length %d: response ended before confirmation: %+v", length, r)
		case <-time.After(100 * time.Millisecond):
		}
		if got := len(w.bytes()); got != early {
			t.Fatalf("length %d: wrote %d bytes before confirmation, want %d", length, got, early)
		}
		close(src.release)
		r := <-done
		if r.rerr != nil || r.werr != nil || r.n != length {
			t.Fatalf("length %d: %+v", length, r)
		}
		wantSource(t, g, 1000, w.bytes())
		if c := src.calls.Load(); c != 1 {
			t.Fatalf("length %d: %d early reads, want only the first", length, c)
		}
	}
}

// A failed confirmation ends the response after the early bytes.
func TestCopyFromAbortsWhenProvisionalConfirmFails(t *testing.T) {
	src := &provisionalSource{early: 100, release: make(chan struct{}), fail: core.ErrArticleCorrupt}
	close(src.release)
	_, _, w, done := startProvisionalCopy(t, src, context.Background(), 64<<10, false, newProvisionalGrant(nil))
	r := <-done
	if !errors.Is(r.rerr, core.ErrArticleCorrupt) || r.n != 100 || len(w.bytes()) != 100 {
		t.Fatalf("%+v, %d bytes written", r, len(w.bytes()))
	}
	if !errors.Is(r.rerr, articleprefix.ErrUnconfirmed) {
		t.Fatalf("failed confirmation not marked as such: %v", r.rerr)
	}
}

// A direct range whose early bytes fail to confirm ends there: no failover
// or other source continues after bytes that already left.
func TestDirectRangeEndsOnFailedConfirmation(t *testing.T) {
	src := &provisionalSource{early: 100, release: make(chan struct{}), fail: core.ErrArticleCorrupt}
	close(src.release)
	h := newHarness(t, []*fakeRelease{mkv("A", 1<<20, time.Minute), mkv("B", 1<<20, time.Minute)}, []string{"A", "B"})
	h.m.deps.Engine = &provisionalEngine{Engine: h.engine, source: src}
	ps := h.prepare(owner, movieKey, "provisional")
	s := h.m.lookup(ps.ID)
	g := s.current()
	w := &recordWriter{}
	err := h.m.streamClientRange(context.Background(), w, s, g, 1000, 64<<10, false, true, newProvisionalGrant(g))
	if !errors.Is(err, articleprefix.ErrUnconfirmed) || len(w.bytes()) != 100 || s.current() != g || src.calls.Load() != 1 {
		t.Fatalf("err %v, %d bytes written, switched %v, %d early reads", err, len(w.bytes()), s.current() != g, src.calls.Load())
	}
}

// One response gets one early read, however many reads (ranges, retries)
// it makes.
func TestCopyFromProvisionalOncePerResponse(t *testing.T) {
	src := &provisionalSource{early: 100, release: make(chan struct{})}
	close(src.release)
	ctx := context.Background()
	grant := newProvisionalGrant(nil)
	h, g, _, done := startProvisionalCopy(t, src, ctx, 4096, false, grant)
	if r := <-done; r.rerr != nil || r.werr != nil {
		t.Fatalf("%+v", r)
	}
	if n, rerr, werr := h.m.copyRange(ctx, &recordWriter{}, g, 8192, 4096, func(int) {}, false, grant); n != 4096 || rerr != nil || werr != nil {
		t.Fatalf("second range %d %v %v", n, rerr, werr)
	}
	if c := src.calls.Load(); c != 1 {
		t.Fatalf("%d early reads in one response, want 1", c)
	}
}
