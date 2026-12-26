package playback

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestWebDAVServesRangesWithCurrentFileETag(t *testing.T) {
	const size = 10000
	h := newHarness(t, []*fakeRelease{mkv("A", size, time.Minute), mkv("B", size, time.Minute)}, []string{"A", "B"})
	caps := defaultCaps("mount")
	caps.Protocol = "webdav"
	open := func(release string) string {
		t.Helper()
		ps, err := h.m.PrepareSurface(context.Background(), friend, movieKey, caps, release, true)
		if err != nil {
			t.Fatal(err)
		}
		if !h.m.MarkSurfaceOpened(ps.ID) {
			t.Fatal("source did not open")
		}
		return ps.ID
	}
	get := func(id string, validators ...string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/webdav/file", nil)
		req.Header.Set("Range", "bytes=0-9")
		for _, validator := range validators {
			req.Header.Add("If-Range", validator)
		}
		req.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		h.m.ServeRange(w, req, id)
		return w
	}
	a := open("A")
	actualSize, tagA, ok := h.m.WebDAVFileMetadata(a)
	if !ok || tagA == "" || actualSize != size {
		t.Fatalf("release A metadata = %d %q %t", actualSize, tagA, ok)
	}
	if res := get(a, tagA); res.Code != http.StatusPartialContent || res.Header().Get("ETag") != tagA || res.Body.String() != string(expected("A", 0, 10)) {
		t.Fatalf("matching If-Range status=%d headers=%v bytes=%d", res.Code, res.Header(), res.Body.Len())
	}
	h.m.Stop(a)
	reopened := open("A")
	if _, tag, ok := h.m.WebDAVFileMetadata(reopened); !ok || tag != tagA {
		t.Fatalf("reopened A tag=%q want=%q", tag, tagA)
	}
	h.m.Stop(reopened)
	b := open("B")
	_, tagB, ok := h.m.WebDAVFileMetadata(b)
	if !ok || tagB == "" || tagB == tagA {
		t.Fatalf("equal-sized replacement did not change the tag: %q -> %q", tagA, tagB)
	}
	for _, validators := range [][]string{{tagA}, {"W/" + tagB}, {tagB, tagA}, {""}, {"Wed, 21 Oct 2015 07:28:00 GMT"}} {
		res := get(b, validators...)
		if res.Code != http.StatusOK || res.Header().Get("Content-Range") != "" ||
			res.Header().Get("ETag") != tagB || res.Body.String() != string(expected("B", 0, size)) {
			t.Fatalf("If-Range=%q status=%d headers=%v bytes=%d", validators, res.Code, res.Header(), res.Body.Len())
		}
	}
}

func TestWebDAVETagRequiresConcreteFileRevision(t *testing.T) {
	s := &session{ident: identity{key: movieKey}}
	file := func(size int64, sourceHash string) *generation {
		return &generation{
			sess: s,
			src:  &fakeSource{rel: mkv("release", size, time.Minute)},
			res:  &core.Resolution{Release: core.Release{ID: "release", SourceHash: sourceHash}},
		}
	}
	_, unknown, ok := file(100, "").webDAVFileMetadata()
	if !ok || unknown != "" {
		t.Fatalf("unverified revision received a validator %q", unknown)
	}
	_, original, _ := file(100, "descriptor-a").webDAVFileMetadata()
	_, newRevision, _ := file(100, "descriptor-b").webDAVFileMetadata()
	_, newSize, _ := file(101, "descriptor-a").webDAVFileMetadata()
	if original == "" || newRevision == "" || newSize == "" || original == newRevision || original == newSize {
		t.Fatalf("validators for original, revised, resized file = %q, %q, %q", original, newRevision, newSize)
	}
}

func TestWebDAVArticlePrefix(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		fail    error
		want    int
		calls   int32
	}{
		{"verified", true, nil, 9000, 1},
		{"abort on corruption", true, core.ErrArticleCorrupt, 100, 1},
		{"disabled", false, nil, 9000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 1<<20, time.Minute)}, []string{"A"})
			src := &provisionalSource{early: 100, release: make(chan struct{}), fail: tc.fail}
			close(src.release)
			h.m.deps.Engine = &provisionalEngine{Engine: h.engine, source: src}
			cfg := h.m.config()
			cfg.Usenet.ServeArticlePrefix = tc.enabled
			h.m.SetConfig(cfg)
			caps := defaultCaps("mount")
			caps.Protocol = "webdav"
			ps, err := h.m.PrepareSurface(context.Background(), friend, movieKey, caps, "A", true)
			if err != nil {
				t.Fatal(err)
			}
			if !h.m.MarkSurfaceOpened(ps.ID) {
				t.Fatal("source did not open")
			}
			req := httptest.NewRequest(http.MethodGet, "/webdav/file", nil)
			req.Header.Set("Range", "bytes=1000-9999")
			rec := httptest.NewRecorder()
			var aborted any
			func() {
				defer func() { aborted = recover() }()
				h.m.ServeRange(rec, req, ps.ID)
			}()
			if (tc.fail != nil && aborted != http.ErrAbortHandler) || (tc.fail == nil && aborted != nil) {
				t.Fatalf("abort = %v, confirmation error: %v", aborted, tc.fail)
			}
			if rec.Code != http.StatusPartialContent || rec.Body.Len() != tc.want || src.calls.Load() != tc.calls {
				t.Fatalf("status %d, bytes %d, provisional reads %d", rec.Code, rec.Body.Len(), src.calls.Load())
			}
			if got, want := rec.Body.String(), string(expected("A", 1000, int64(tc.want))); got != want {
				t.Fatal("WebDAV served unexpected bytes")
			}
		})
	}
}
