package playback

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// viewEngine opens its sources as viewSource.
type viewEngine struct {
	core.Engine
	source *viewSource
}

func (e *viewEngine) Open(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	src, err := e.Engine.Open(ctx, id, nzb)
	if err != nil {
		return nil, err
	}
	e.source.MediaSource = src
	return e.source, nil
}

// viewSource lends its bytes as views of fresh memory in 100,003-byte
// pieces, as the stream engine lends decoded segments, and counts the bytes
// it lent and copied.
type viewSource struct {
	core.MediaSource
	lent, copied atomic.Int64
	copyViews    bool // answer ReadViewsAtContext with nil views, the bytes in p
}

func (s *viewSource) ReadAtContext(_ context.Context, p []byte, off int64) (int, error) {
	n, err := s.MediaSource.ReadAt(p, off)
	s.copied.Add(int64(n))
	return n, err
}

func (s *viewSource) ReadViewsAtContext(ctx context.Context, p []byte, off int64) (int, [][]byte, error) {
	if s.copyViews {
		n, err := s.ReadAtContext(ctx, p, off)
		return n, nil, err
	}
	b := make([]byte, len(p))
	var views [][]byte
	n, err := s.MediaSource.ReadAt(b, off)
	for i := 0; i < n; i += 100_003 {
		views = append(views, b[i:min(n, i+100_003)])
	}
	s.lent.Add(int64(n))
	return n, views, err
}

// copyRange sends a lending source's views in order, copying nothing.
func TestCopyRangeWritesLentViews(t *testing.T) {
	for _, copyViews := range []bool{false, true} {
		t.Run(map[bool]string{false: "lent", true: "copied"}[copyViews], func(t *testing.T) {
			testCopyRangeWritesViews(t, copyViews)
		})
	}
}

// testCopyRangeWritesViews: with copyViews the source answers with nil views
// and the bytes in its buffer, which copyRange must send instead.
func testCopyRangeWritesViews(t *testing.T, copyViews bool) {
	src := &viewSource{copyViews: copyViews}
	// Production chunk size, so each chunk holds about ten views.
	h := newHarness(t, []*fakeRelease{mkv("A", 8<<20, time.Minute)}, []string{"A"},
		func(_ *harness, o *Options) { o.ChunkSize = 1 << 20 })
	h.m.deps.Engine = &viewEngine{Engine: h.engine, source: src}
	ps := h.prepare(owner, movieKey, "views")
	g := h.m.lookup(ps.ID).current()
	const off, length = 1000, 5<<20 + 17
	lent, copied := src.lent.Load(), src.copied.Load()
	w := &recordWriter{}
	n, rerr, werr := h.m.copyRange(context.Background(), w, g, off, length, func(int) {}, false, nil)
	if n != length || rerr != nil || werr != nil {
		t.Fatalf("copy %d %v %v", n, rerr, werr)
	}
	want := make([]byte, length)
	if _, err := src.MediaSource.ReadAt(want, off); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(w.bytes(), want) {
		t.Fatal("served bytes differ from the source")
	}
	l, c := src.lent.Load()-lent, src.copied.Load()-copied
	if copyViews {
		l, c = c, l
	}
	if l != length || c != 0 {
		t.Fatalf("copyViews=%v: lent %d, copied %d bytes; want %d", copyViews, src.lent.Load()-lent, src.copied.Load()-copied, int64(length))
	}
}

// shortWriter accepts limit bytes, then writes short (or fails, with err).
type shortWriter struct {
	limit, n, calls int
	err             error
}

func (w *shortWriter) Write(p []byte) (int, error) {
	w.calls++
	k := min(len(p), max(0, w.limit-w.n))
	w.n += k
	if k < len(p) {
		return k, w.err
	}
	return k, nil
}

// A chunk of views stops at the first view the writer does not take whole,
// counting the bytes it did take: a short write is io.ErrShortWrite.
func TestChunkWriteStopsAtShortWrite(t *testing.T) {
	views := [][]byte{bytes.Repeat([]byte{1}, 100), bytes.Repeat([]byte{2}, 100), bytes.Repeat([]byte{3}, 100)}
	broken := errors.New("broken pipe")
	for _, c := range []struct {
		name string
		err  error
		want error
	}{{"short", nil, io.ErrShortWrite}, {"error", broken, broken}} {
		w := &shortWriter{limit: 150, err: c.err}
		n, err := chunk{n: 300, views: views}.write(w)
		// The third view is never offered to the writer.
		if n != 150 || !errors.Is(err, c.want) || w.n != 150 || w.calls != 2 {
			t.Fatalf("%s: write = %d, %v after %d calls; want 150, %v after 2", c.name, n, err, w.calls, c.want)
		}
	}
}

// ServeRange lends views over HTTP/1.1 TLS, but copies into its pooled buffer
// over HTTP/2 so segment backing arrays do not sit in net/http's pooled
// writeData frame metadata after Write returns.
func TestServeRangeCopiesOnHTTP2(t *testing.T) {
	src := &viewSource{}
	h := newHarness(t, []*fakeRelease{mkv("A", 4<<20, time.Minute)}, []string{"A"},
		func(_ *harness, o *Options) { o.ChunkSize = 1 << 20 })
	h.m.deps.Engine = &viewEngine{Engine: h.engine, source: src}
	ps := h.prepare(owner, movieKey, "views-h2")

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.m.ServeRange(w, r, ps.ID)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	const off, length = 1000, 300_000
	want := make([]byte, length)
	if _, err := src.MediaSource.ReadAt(want, off); err != nil {
		t.Fatal(err)
	}

	h1Transport := srv.Client().Transport.(*http.Transport).Clone()
	h1Transport.ForceAttemptHTTP2 = false
	h1Transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	h1Transport.TLSClientConfig = h1Transport.TLSClientConfig.Clone()
	h1Transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	h1Client := &http.Client{Transport: h1Transport}
	defer h1Transport.CloseIdleConnections()

	for _, tc := range []struct {
		name      string
		client    *http.Client
		wantProto int
		wantLent  int64
		wantCopy  int64
	}{
		{"http1.1", h1Client, 1, length, 0},
		{"http2", srv.Client(), 2, 0, length},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lent0, copied0 := src.lent.Load(), src.copied.Load()
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+length-1))
			resp, err := tc.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusPartialContent || resp.ProtoMajor != tc.wantProto {
				t.Fatalf("status=%d proto=%s; want 206 HTTP/%d", resp.StatusCode, resp.Proto, tc.wantProto)
			}
			if !bytes.Equal(body, want) {
				t.Fatal("response body differs from source")
			}
			gotLent, gotCopy := src.lent.Load()-lent0, src.copied.Load()-copied0
			if gotLent != tc.wantLent || gotCopy != tc.wantCopy {
				t.Fatalf("lent=%d copied=%d; want lent=%d copied=%d", gotLent, gotCopy, tc.wantLent, tc.wantCopy)
			}
		})
	}
}
