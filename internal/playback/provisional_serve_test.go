package playback

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/articleprefix"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/stream"
)

// serveProvisional serves one direct-play request with the setting on,
// returning the response and what ServeRange panicked with.
func serveProvisional(t *testing.T, src *provisionalSource, rangeHeader string, strict bool) (rec *httptest.ResponseRecorder, aborted any) {
	t.Helper()
	var ctx func(context.Context) context.Context
	if strict {
		ctx = func(c context.Context) context.Context {
			return core.WithRangeResponse(c, core.RangeResponse{StrictRanges: true})
		}
	}
	return serveProvisionalCtx(t, src, rangeHeader, ctx)
}

func serveProvisionalCtx(t *testing.T, src *provisionalSource, rangeHeader string, ctx func(context.Context) context.Context) (rec *httptest.ResponseRecorder, aborted any) {
	t.Helper()
	return serveProvisionalRequest(t, src, rangeHeader, "", func(*session) func(context.Context) context.Context { return ctx })
}

func serveProvisionalSetup(t *testing.T, src *provisionalSource, rangeHeader string, setup func(*session) func(context.Context) context.Context) (rec *httptest.ResponseRecorder, aborted any) {
	t.Helper()
	return serveProvisionalRequest(t, src, rangeHeader, "", setup)
}

// serveProvisionalRequest is serveProvisional with an If-Range header and a
// setup that may change the session and returns a request context change.
func serveProvisionalRequest(t *testing.T, src *provisionalSource, rangeHeader, ifRange string, setup func(*session) func(context.Context) context.Context, controls ...func(*Manager, *http.Request, http.ResponseWriter, string)) (rec *httptest.ResponseRecorder, aborted any) {
	t.Helper()
	h := newHarness(t, []*fakeRelease{mkv("A", 1<<20, time.Minute)}, []string{"A"})
	cfg := h.m.config()
	cfg.Usenet.ServeArticlePrefix = true
	h.m.SetConfig(cfg)
	h.m.deps.Engine = &provisionalEngine{Engine: h.engine, source: src}
	ps := h.prepare(owner, movieKey, "provisional")
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Range", rangeHeader)
	if ifRange != "" {
		r.Header.Set("If-Range", ifRange)
	}
	if ctx := setup(h.m.lookup(ps.ID)); ctx != nil {
		r = r.WithContext(ctx(r.Context()))
	}
	src.reads.Store(0) // preparing the session reads the source
	rec = httptest.NewRecorder()
	func() {
		defer func() { aborted = recover() }()
		if len(controls) != 0 {
			controls[0](h.m, r, rec, ps.ID)
		} else {
			h.m.ServeRange(rec, r, ps.ID)
		}
	}()
	return rec, aborted
}

// Strict ranges (every Vela original direct play) still get the early
// read on the session's own source; a replaced generation or a recovered
// revision does not.
func TestServeRangeEarlyReadOnlyOnTheAdoptedSource(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(*session) func(context.Context) context.Context
		status int
		want   int32
	}{
		{"strict original direct play", func(*session) func(context.Context) context.Context {
			return func(c context.Context) context.Context {
				return core.WithRangeResponse(c, core.RangeResponse{StrictRanges: true})
			}
		}, http.StatusPartialContent, 1},
		{"replaced generation", func(s *session) func(context.Context) context.Context {
			s.mu.Lock()
			s.virtualGen = &generation{res: s.cur.res}
			s.mu.Unlock()
			return nil
		}, http.StatusConflict, 0},
		{"recovered revision", func(s *session) func(context.Context) context.Context {
			s.mu.Lock()
			s.originalRevision = "rev"
			s.mu.Unlock()
			return func(c context.Context) context.Context {
				return core.WithOriginalRange(c, core.OriginalRange{Revision: "rev"})
			}
		}, http.StatusPartialContent, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &provisionalSource{early: 100, release: make(chan struct{})}
			close(src.release)
			rec, aborted := serveProvisionalSetup(t, src, "bytes=1000-9999", tc.setup)
			if aborted != nil || rec.Code != tc.status || (tc.status == http.StatusPartialContent && rec.Body.Len() != 9000) {
				t.Fatalf("%d, %d bytes, panic %v", rec.Code, rec.Body.Len(), aborted)
			}
			if tc.status == http.StatusConflict && rec.Header().Get("Content-Range") != "" {
				t.Fatal("stale response advertised replacement range bytes")
			}
			if n := src.calls.Load(); n != tc.want {
				t.Fatalf("%d early reads, want %d", n, tc.want)
			}
		})
	}
}

// A strict request's If-Range mismatch and malformed range are answered
// before any body: no read of the source starts, early or not.
func TestServeRangeStrictRefusalsReadNothing(t *testing.T) {
	strict := func(*session) func(context.Context) context.Context {
		return func(c context.Context) context.Context {
			return core.WithRangeResponse(c, core.RangeResponse{StrictRanges: true})
		}
	}
	for _, tc := range []struct {
		rangeHeader, ifRange string
		code                 int
	}{
		{"bytes=1000-9999", `"another"`, http.StatusPreconditionFailed},
		{"bytes=x-y", "", http.StatusRequestedRangeNotSatisfiable},
	} {
		src := &provisionalSource{early: 100, release: make(chan struct{})}
		close(src.release)
		rec, aborted := serveProvisionalRequest(t, src, tc.rangeHeader, tc.ifRange, strict)
		if aborted != nil || rec.Code != tc.code {
			t.Fatalf("%s: %d, panic %v, want %d", tc.rangeHeader, rec.Code, aborted, tc.code)
		}
		if src.calls.Load() != 0 || src.reads.Load() != 0 {
			t.Fatalf("%s: %d early reads, %d reads before a refusal", tc.rangeHeader, src.calls.Load(), src.reads.Load())
		}
	}
}

// After early bytes went out, a failed confirmation aborts the HTTP
// response: it must not end as if complete.
func TestServeRangeAbortsAfterFailedConfirmation(t *testing.T) {
	for _, rh := range []string{"bytes=1000-9999"} {
		src := &provisionalSource{early: 100, release: make(chan struct{}), fail: core.ErrArticleCorrupt}
		close(src.release)
		rec, aborted := serveProvisional(t, src, rh, false)
		if aborted != http.ErrAbortHandler {
			t.Fatalf("%s: response ended with panic %v after %d bytes, want an aborted handler", rh, aborted, rec.Body.Len())
		}
		if got := rec.Body.Len(); got != src.early {
			t.Fatalf("%s: response sent %d bytes before abort, want the %d unchecked bytes", rh, got, src.early)
		}
	}
}

// swappedSource serves another valid copy of the head article to plain
// reads once the early bytes have been confirmed, as a refetch after the
// confirmed copy was evicted could.
type swappedSource struct {
	*provisionalSource
	articleEnd int64
}

func (s *swappedSource) ReadAt(p []byte, off int64) (int, error) {
	n, err := s.provisionalSource.ReadAt(p, off)
	for i := range n {
		if off+int64(i) < s.articleEnd {
			p[i] ^= 0x5a
		}
	}
	return n, err
}

type swappedEngine struct {
	core.Engine
	source *swappedSource
}

func (e *swappedEngine) Open(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	src, err := e.Engine.Open(ctx, id, nzb)
	if err != nil {
		return nil, err
	}
	e.source.MediaSource = src
	return e.source, nil
}

// The rest of the head article comes from the copy the early bytes were
// confirmed against, never from another copy read afterwards.
func TestCopyFromServesHeadArticleFromConfirmedCopy(t *testing.T) {
	const off, length = 1000, 256 << 10
	src := &swappedSource{provisionalSource: &provisionalSource{early: 100, release: make(chan struct{}), restTo: off + 64<<10}, articleEnd: off + 64<<10}
	close(src.release)
	h := newHarness(t, []*fakeRelease{mkv("A", 1<<20, time.Minute)}, []string{"A"})
	h.m.deps.Engine = &swappedEngine{Engine: h.engine, source: src}
	ps := h.prepare(owner, movieKey, "provisional")
	g := h.m.lookup(ps.ID).current()
	w := &recordWriter{}
	n, rerr, werr := h.m.copyRange(context.Background(), w, g, off, length, func(int) {}, false, newProvisionalGrant(g))
	if n != length || rerr != nil || werr != nil {
		t.Fatalf("copy %d %v %v", n, rerr, werr)
	}
	want := make([]byte, length)
	if _, err := src.provisionalSource.ReadAt(want, off); err != nil {
		t.Fatal(err)
	}
	got := w.bytes()
	head := int(src.articleEnd - off)
	if !bytes.Equal(got[:head], want[:head]) {
		t.Fatal("the head article mixes the confirmed copy with another")
	}
	for i := head; i < len(got); i++ {
		if got[i] != want[i] {
			t.Fatalf("byte %d past the head article differs", i)
		}
	}
}

// Two ranges of one response may fall in the same article, so a
// multi-range response never gets the early read.
func TestServeRangeMultiRangeGetsNoEarlyRead(t *testing.T) {
	src := &provisionalSource{early: 100, release: make(chan struct{})}
	close(src.release)
	rec, aborted := serveProvisional(t, src, "bytes=1000-9999,20000-29999", false)
	if aborted != nil || rec.Code != http.StatusPartialContent {
		t.Fatalf("%d, panic %v", rec.Code, aborted)
	}
	if n := src.calls.Load(); n != 0 {
		t.Fatalf("%d early reads for a multi-range response", n)
	}
}

// A response another node relays to its client never gets the early read:
// the relay could not pass an abort on.
func TestServeRangeUsesCheckedBytesForRelaysAndWhenDisabled(t *testing.T) {
	for _, tc := range []struct {
		name  string
		serve func(*Manager, *http.Request, http.ResponseWriter, string)
	}{
		{"forwarded delivery", func(m *Manager, req *http.Request, w http.ResponseWriter, id string) {
			req.Header.Set(core.DeliveryHopHeader, "1")
			m.ServeRange(w, req, id)
		}},
		{"prepared bytes", func(m *Manager, req *http.Request, w http.ResponseWriter, id string) {
			m.ServeRelayedRange(w, req, id)
		}},
		{"setting off", func(m *Manager, req *http.Request, w http.ResponseWriter, id string) {
			cfg := m.config()
			cfg.Usenet.ServeArticlePrefix = false
			m.SetConfig(cfg)
			m.ServeRange(w, req, id)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &provisionalSource{early: 100, release: make(chan struct{}), fail: core.ErrArticleCorrupt}
			close(src.release)
			rec, aborted := serveProvisionalRequest(t, src, "bytes=1000-9999", "", func(*session) func(context.Context) context.Context {
				return nil
			}, tc.serve)
			if aborted != nil || rec.Code != http.StatusPartialContent || rec.Body.Len() != 9000 || src.calls.Load() != 0 {
				t.Fatalf("%d, %d bytes, panic %v, %d provisional reads", rec.Code, rec.Body.Len(), aborted, src.calls.Load())
			}
			want := make([]byte, 9000)
			if _, err := src.MediaSource.ReadAt(want, 1000); err != nil || !bytes.Equal(rec.Body.Bytes(), want) {
				t.Fatalf("range differs from checked source bytes: %v", err)
			}
		})
	}
}

// When the early bytes alone would complete the range, nothing has been
// written when their confirmation fails: the session fails over as after
// any failed read, and the response is not aborted.
func TestShortRangeFailsOverWhenNothingWasSent(t *testing.T) {
	// The second is what the engine returns when no copy carried a CRC
	// that applies to it, or the checked copy differs.
	for _, fail := range []error{core.ErrArticleCorrupt, stream.ErrCorrupt} {
		t.Run(fail.Error(), func(t *testing.T) { shortRangeFailsOver(t, fail) })
	}
}

func shortRangeFailsOver(t *testing.T, fail error) {
	src := &provisionalSource{early: 100, release: make(chan struct{}), fail: fail}
	close(src.release)
	h := newHarness(t, []*fakeRelease{mkv("A", 1<<20, time.Minute), mkv("B", 1<<20, time.Minute)}, []string{"A", "B"})
	h.m.deps.Engine = &provisionalEngine{Engine: h.engine, source: src}
	ps := h.prepare(owner, movieKey, "provisional")
	s := h.m.lookup(ps.ID)
	g := s.current()
	w := &recordWriter{}
	err := h.m.streamClientRange(context.Background(), w, s, g, 1000, 50, false, true, newProvisionalGrant(g))
	// The failover is the ordinary one: this harness's other release
	// needs a new playback decision, so the range then ends for it.
	if errors.Is(err, articleprefix.ErrUnconfirmed) || len(w.bytes()) != 0 || s.current() == g || src.calls.Load() != 1 {
		t.Fatalf("err %v, %d bytes written, switched %v, %d early reads", err, len(w.bytes()), s.current() != g, src.calls.Load())
	}
}

// The early read is granted for the generation the response was decided
// on: when a compatible replacement serves the range instead, its reads are
// ordinary.
func TestCopyFromGrantStaysWithItsGeneration(t *testing.T) {
	src := &provisionalSource{early: 100, release: make(chan struct{})}
	close(src.release)
	h := newHarness(t, []*fakeRelease{mkv("A", 1<<20, time.Minute)}, []string{"A"})
	h.m.deps.Engine = &provisionalEngine{Engine: h.engine, source: src}
	ps := h.prepare(owner, movieKey, "provisional")
	g := h.m.lookup(ps.ID).current()
	decided := &generation{res: g.res} // the generation before a swap
	w := &recordWriter{}
	n, rerr, werr := h.m.copyRange(context.Background(), w, g, 1000, 64<<10, func(int) {}, false, newProvisionalGrant(decided))
	if n != 64<<10 || rerr != nil || werr != nil {
		t.Fatalf("copy %d %v %v", n, rerr, werr)
	}
	if c := src.calls.Load(); c != 0 {
		t.Fatalf("%d early reads from a generation the grant was not decided for", c)
	}
}
