package kindstream

import (
	"bytes"
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// latencySource models a source that costs one round trip per ReadAt.
type latencySource struct {
	data    []byte
	latency time.Duration
	calls   atomic.Int64
}

func (s *latencySource) ReadAt(p []byte, off int64) (int, error) {
	s.calls.Add(1)
	time.Sleep(s.latency)
	if off >= int64(len(s.data)) {
		return 0, io.EOF
	}
	n := copy(p, s.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
func (s *latencySource) Size() int64  { return int64(len(s.data)) }
func (s *latencySource) Name() string { return "x.flac" }
func (s *latencySource) MIME() string { return "audio/flac" }
func (s *latencySource) Close() error { return nil }

func testData(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*131 + i>>8)
	}
	return b
}

func readAll(t *testing.T, r io.ReaderAt, size int64, chunk int) []byte {
	t.Helper()
	out := make([]byte, 0, size)
	buf := make([]byte, chunk)
	for off := int64(0); off < size; {
		n, err := r.ReadAt(buf, off)
		out = append(out, buf[:n]...)
		off += int64(n)
		if err != nil && !(err == io.EOF && off >= size) {
			t.Fatalf("read at %d: %v", off, err)
		}
	}
	return out
}

func TestWindowedReadAheadSequentialSmallReadsAreFewRequests(t *testing.T) {
	const size = 24<<20 + 12345
	for _, chunk := range []int{64 << 10, 1 << 20} {
		src := &latencySource{data: testData(size)}
		w := NewWindowedReadAhead(src, WindowedReadAheadMin, WindowedReadAheadMax)
		got := readAll(t, w, size, chunk)
		if !bytes.Equal(got, src.data) {
			t.Fatalf("chunk %d: data mismatch", chunk)
		}
		// 1 MiB, 4 MiB, then 4 MiB windows: at most 8 upstream requests,
		// against size/chunk (384 or 24) without the window.
		if c := src.calls.Load(); c > 8 {
			t.Fatalf("chunk %d: %d upstream requests, want <= 8", chunk, c)
		}
	}
}

func TestWindowedReadAheadSeekRestartsAndTwoStreamsDoNotThrash(t *testing.T) {
	const size = 16 << 20
	src := &latencySource{data: testData(size)}
	w := NewWindowedReadAhead(src, WindowedReadAheadMin, WindowedReadAheadMax)
	buf := make([]byte, 64<<10)
	// Playhead near the start interleaved with a tail (index) read.
	for i := 0; i < 8; i++ {
		for _, off := range []int64{int64(i) * 64 << 10, size - 1<<20 + int64(i)*64<<10} {
			n, err := w.ReadAt(buf, off)
			if err != nil || n != len(buf) || !bytes.Equal(buf, src.data[off:off+int64(n)]) {
				t.Fatalf("read at %d: n=%d err=%v", off, n, err)
			}
		}
	}
	if c := src.calls.Load(); c != 2 {
		t.Fatalf("interleaved head/tail used %d requests, want 2", c)
	}
	// Seek into the middle: one new request of the minimum window.
	before := src.calls.Load()
	off := int64(7<<20 + 5)
	if n, err := w.ReadAt(buf, off); err != nil || n != len(buf) || !bytes.Equal(buf, src.data[off:off+int64(n)]) {
		t.Fatalf("seek read: n=%d err=%v", n, err)
	}
	if c := src.calls.Load() - before; c != 1 {
		t.Fatalf("seek used %d requests, want 1", c)
	}
}

func TestWindowedReadAheadEOFAndLargeReads(t *testing.T) {
	const size = 6<<20 + 7
	src := &latencySource{data: testData(size)}
	w := NewWindowedReadAhead(src, WindowedReadAheadMin, WindowedReadAheadMax)
	buf := make([]byte, 5<<20) // larger than a window: direct read
	n, err := w.ReadAt(buf, 100)
	if err != nil || n != len(buf) || !bytes.Equal(buf, src.data[100:100+n]) {
		t.Fatalf("large read: n=%d err=%v", n, err)
	}
	tail := make([]byte, 1<<20)
	n, err = w.ReadAt(tail, size-100)
	if n != 100 || err != io.EOF || !bytes.Equal(tail[:n], src.data[size-100:]) {
		t.Fatalf("tail read: n=%d err=%v", n, err)
	}
	if n, err = w.ReadAt(tail, size); n != 0 || err != io.EOF {
		t.Fatalf("read at size: n=%d err=%v", n, err)
	}
}

func TestWindowedReadAheadConcurrentAndCancel(t *testing.T) {
	const size = 8 << 20
	src := &latencySource{data: testData(size), latency: time.Millisecond}
	w := NewWindowedReadAhead(src, WindowedReadAheadMin, WindowedReadAheadMax)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			buf := make([]byte, 32<<10)
			for off := int64(g) * (1 << 20); off < int64(g+1)*(1<<20); off += int64(len(buf)) {
				n, err := w.ReadAt(buf, off)
				if err != nil || !bytes.Equal(buf[:n], src.data[off:off+int64(n)]) {
					t.Errorf("g%d read at %d: n=%d err=%v", g, off, n, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := w.(interface {
		ReadAtContext(context.Context, []byte, int64) (int, error)
	}).ReadAtContext(ctx, make([]byte, 10), 5<<20); err == nil {
		t.Fatal("cancelled read succeeded")
	}
	_ = w.Close()
}

func TestWindowedReadAheadCloseAndIdleEvictBuffers(t *testing.T) {
	const size = 4 << 20
	src := &latencySource{data: testData(size)}
	w := newWindowedReadAhead(src, WindowedReadAheadMin, WindowedReadAheadMax, 25*time.Millisecond, time.Now).(*windowedReadAhead)
	buf := make([]byte, 64<<10)
	if _, err := w.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ReadAt(buf, 2<<20); err != nil {
		t.Fatal(err)
	}
	if got := w.bufferedBytes(); got < 2*WindowedReadAheadMin {
		t.Fatalf("buffered = %d, want >= %d", got, 2*WindowedReadAheadMin)
	}
	// Idle eviction drops both windows.
	deadline := time.Now().Add(time.Second)
	for w.bufferedBytes() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := w.bufferedBytes(); got != 0 {
		t.Fatalf("idle buffered = %d, want 0", got)
	}
	// Re-populate and verify Close releases immediately.
	if _, err := w.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got := w.bufferedBytes(); got != 0 {
		t.Fatalf("after Close buffered = %d, want 0", got)
	}
}

type gatedSource struct {
	data    []byte
	gateOff int64
	entered chan struct{}
	release chan struct{}
}

func (g *gatedSource) ReadAt(p []byte, off int64) (int, error) {
	return g.ReadAtContext(context.Background(), p, off)
}

func (g *gatedSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if off == g.gateOff {
		select {
		case g.entered <- struct{}{}:
		default:
		}
		select {
		case <-g.release:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	if off >= int64(len(g.data)) {
		return 0, io.EOF
	}
	n := copy(p, g.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
func (g *gatedSource) Size() int64  { return int64(len(g.data)) }
func (g *gatedSource) Name() string { return "x.flac" }
func (g *gatedSource) MIME() string { return "audio/flac" }
func (g *gatedSource) Close() error { return nil }

func TestWindowedReadAheadCacheHitDoesNotBlockOnRefill(t *testing.T) {
	const size = 8 << 20
	src := &gatedSource{
		data:    testData(size),
		gateOff: 4 << 20,
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	w := NewWindowedReadAhead(src, WindowedReadAheadMin, WindowedReadAheadMax)
	defer w.Close()

	// Warm slot 0 at offset 0.
	buf := make([]byte, 64<<10)
	if _, err := w.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	// Start a refill at 4 MiB that blocks inside the upstream source.
	missDone := make(chan error, 1)
	go func() {
		b := make([]byte, 64<<10)
		_, err := w.ReadAt(b, 4<<20)
		missDone <- err
	}()
	<-src.entered

	// Reading from slot 0 must succeed immediately while the refill is blocked.
	hitDone := make(chan error, 1)
	go func() {
		b := make([]byte, 64<<10)
		n, err := w.ReadAt(b, 64<<10)
		if err == nil && !bytes.Equal(b[:n], src.data[64<<10:128<<10]) {
			err = io.ErrUnexpectedEOF
		}
		hitDone <- err
	}()
	select {
	case err := <-hitDone:
		if err != nil {
			t.Fatalf("cache hit failed: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("cache hit blocked on in-flight refill of another window")
	}
	close(src.release)
	if err := <-missDone; err != nil {
		t.Fatalf("miss read failed: %v", err)
	}
}
