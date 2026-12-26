package arrdownload

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type arrPrefixBackend struct {
	Backend
	src core.MediaSource
}

func (b arrPrefixBackend) Connection(context.Context, string) (Connection, bool) {
	return Connection{Secret: "stream-secret"}, true
}

func (b arrPrefixBackend) Open(context.Context, Connection, string, int) (core.MediaSource, error) {
	return b.src, nil
}

type arrPrefixMedia struct {
	media
	offsets []int64
	calls   int
	confirm func() ([]byte, error)
}

func (m *arrPrefixMedia) ReadAt(p []byte, off int64) (int, error) {
	m.offsets = append(m.offsets, off)
	return m.media.ReadAt(p, off)
}

func (m *arrPrefixMedia) ReadAtProvisional(_ context.Context, p []byte, off int64) (int, func(context.Context) ([]byte, error), error) {
	m.calls++
	n, err := m.media.ReadAt(p[:min(len(p), 2)], off)
	return n, func(context.Context) ([]byte, error) { return m.confirm() }, err
}

func TestArrStreamArticlePrefix(t *testing.T) {
	const data = "0123456789abcdef"
	for _, tc := range []struct {
		name, method, rangeHeader, wantBody string
		enabled, corrupt, abort             bool
		wantStatus, wantCalls               int
	}{
		{"confirmed", "GET", "bytes=3-10", "3456789a", true, false, false, 206, 1},
		{"corrupt", "GET", "bytes=3-10", "34", true, true, true, 206, 1},
		{"corrupt entire range", "GET", "bytes=3-4", "", true, true, true, 206, 1},
		{"disabled", "GET", "bytes=3-10", "3456789a", false, false, false, 206, 0},
		{"head", "HEAD", "bytes=3-10", "", true, false, false, 206, 0},
		{"multipart", "GET", "bytes=3-4,8-10", "", true, false, false, 206, 0},
		{"unsatisfiable", "GET", "bytes=99-", "", true, false, false, 416, 0},
		{"relayed", "GET", "bytes=3-10", "3456789a", true, false, false, 206, 0},
		{"download", "GET", "bytes=3-10", "3456789a", true, false, false, 206, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "video/x-matroska")
			src := &arrPrefixMedia{media: media{strings.NewReader(data)}}
			src.confirm = func() ([]byte, error) {
				if tc.rangeHeader == "bytes=3-10" && (!rec.Flushed || rec.Body.String() != "34") {
					t.Errorf("confirmation started before the prefix was flushed: %q", rec.Body.String())
				}
				if tc.corrupt {
					return nil, core.ErrArticleCorrupt
				}
				return []byte("567"), nil
			}
			h := Handler{Backend: arrPrefixBackend{src: src}, ArticlePrefixEnabled: func() bool { return tc.enabled }}
			url := Prefix + "home/stream/grab/0?token=" + StreamToken("stream-secret", "grab", "0")
			r := httptest.NewRequest(tc.method, url, nil)
			r.Header.Set("Range", tc.rangeHeader)
			switch tc.name {
			case "relayed":
				r.Header.Set(core.DeliveryHopHeader, "peer")
			case "download":
				r = r.WithContext(core.WithDownloadRange(r.Context()))
			}
			var aborted any
			func() {
				defer func() { aborted = recover() }()
				h.ServeHTTP(rec, r)
			}()
			if (tc.abort && aborted != http.ErrAbortHandler) || (!tc.abort && aborted != nil) {
				t.Fatalf("abort = %v, expected abort: %t", aborted, tc.abort)
			}
			if rec.Code != tc.wantStatus || src.calls != tc.wantCalls {
				t.Fatalf("status %d, provisional reads %d", rec.Code, src.calls)
			}
			if tc.wantBody != "" || tc.abort || tc.method == http.MethodHead {
				if rec.Body.String() != tc.wantBody {
					t.Fatalf("body = %q, want %q", rec.Body.String(), tc.wantBody)
				}
			}
			if tc.name == "confirmed" && (len(src.offsets) != 1 || src.offsets[0] != 8) {
				t.Fatalf("ordinary reads = %v, expected only the read after the confirmed article", src.offsets)
			}
			if tc.name == "multipart" && !strings.HasPrefix(rec.Header().Get("Content-Type"), "multipart/byteranges;") {
				t.Fatalf("multipart type = %q", rec.Header().Get("Content-Type"))
			}
		})
	}
}

func TestArrStreamCorruptPrefixAbortsHTTPBody(t *testing.T) {
	src := &arrPrefixMedia{
		media:   media{strings.NewReader("0123456789abcdef")},
		confirm: func() ([]byte, error) { return nil, core.ErrArticleCorrupt },
	}
	server := httptest.NewServer(Handler{Backend: arrPrefixBackend{src: src}, ArticlePrefixEnabled: func() bool { return true }})
	defer server.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		server.URL+Prefix+"home/stream/grab/0?token="+StreamToken("stream-secret", "grab", "0"), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=3-10")
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent || resp.ContentLength != 8 ||
		string(got) != "34" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("status=%d length=%d body=%q err=%v", resp.StatusCode, resp.ContentLength, got, err)
	}
}
