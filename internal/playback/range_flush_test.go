package playback

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRangeFlushWaitsForStatus(t *testing.T) {
	rec := httptest.NewRecorder()
	lazy := &lazyHeaderWriter{w: rec, status: http.StatusPartialContent}
	meter := &remoteDeliveryMeter{w: lazy}
	meter.Flush()
	if rec.Flushed {
		t.Fatal("flush committed the response before a body write")
	}
	if _, err := lazy.Write([]byte("prefix")); err != nil {
		t.Fatal(err)
	}
	meter.Flush()
	if !rec.Flushed || rec.Code != http.StatusPartialContent || rec.Body.String() != "prefix" {
		t.Fatalf("flush lost through wrappers: flushed %v status %d body %q", rec.Flushed, rec.Code, rec.Body.String())
	}
}

type flushCountWriter struct {
	*httptest.ResponseRecorder
	flushes      int
	bytesAtFlush int
}

func (w *flushCountWriter) Flush() {
	w.flushes++
	w.bytesAtFlush = w.Body.Len()
	w.ResponseRecorder.Flush()
}

func TestRangeFlushOnceWithoutFailover(t *testing.T) {
	for _, remote := range []bool{false, true} {
		h := newHarness(t, []*fakeRelease{mkv("A", 4<<20, time.Minute)}, []string{"A"}, func(_ *harness, o *Options) { o.ChunkSize = 64 << 10 })
		caps := defaultCaps("flush")
		caps.Remote = remote
		h.m.SetRemoteDeliveryObserver(func(RemoteDeliveryEvent) {})
		ps, err := h.m.Prepare(t.Context(), owner, movieKey, caps)
		if err != nil {
			t.Fatal(err)
		}
		// The first read stops at the 512 KiB boundary, 1000 bytes in; the
		// rest of the 2 MiB range arrives in 64 KiB chunks.
		off, size := int64(firstReadAlign-1000), int64(2<<20)
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+size-1))
		w := &flushCountWriter{ResponseRecorder: httptest.NewRecorder()}
		h.m.ServeRange(w, req, ps.ID)
		if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), expected("A", off, size)) {
			t.Fatalf("remote=%v: status %d, %d bytes", remote, w.Code, w.Body.Len())
		}
		if w.flushes != 1 || w.bytesAtFlush != 1000 {
			t.Fatalf("remote=%v: %d flushes, first after %d bytes; want one after the 1000-byte first read", remote, w.flushes, w.bytesAtFlush)
		}
	}
}
