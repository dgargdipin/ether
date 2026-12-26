package rangefile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const testGap = 32 << 10

var errTestMissing = errors.New("missing article")

// The length is accurate, but an interior span cannot be read. Like a real
// source, the reader can return valid bytes and the failure in the same call.
type gapReader struct{}

func (gapReader) ReadAt(p []byte, off int64) (int, error) {
	if off >= 2*testGap {
		clear(p)
		return len(p), nil
	}
	n := int(min(int64(len(p)), max(0, testGap-off)))
	clear(p[:n])
	if n < len(p) {
		return n, errTestMissing
	}
	return n, nil
}

func TestCheckedRangeInteriorReadFailure(t *testing.T) {
	const size = 3 * testGap
	var failures atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/unchecked" {
			Serve(w, r, "video.mkv", "source", size, time.Time{}, io.NewSectionReader(gapReader{}, 0, size))
			return
		}
		ServeChecked(w, r, "video.mkv", "source", size, time.Time{}, gapReader{}, func(offset int64, err error) {
			failures.Add(1)
			if offset != testGap || !errors.Is(err, errTestMissing) {
				t.Errorf("read failure at %d: %v", offset, err)
			}
		})
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	for _, tt := range []struct {
		name, path, method, ranges string
		status, bytes              int
		failure                    string
	}{
		{"old response ends normally on the wire", "/unchecked", "GET", "bytes=0-", 206, testGap, "unexpected EOF"},
		{"first read fails", "/", "GET", "bytes=32768-", 503, 0, ""},
		{"first read fails before multipart framing", "/", "GET", "bytes=32768-32770,65536-65538", 503, 0, ""},
		{"failure after data resets stream", "/", "GET", "bytes=0-", 206, testGap, "INTERNAL_ERROR"},
		{"range after gap", "/", "GET", "bytes=65536-", 206, testGap, ""},
		{"head never reads", "/", "HEAD", "bytes=32768-", 206, 0, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(tt.method, server.URL+tt.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", tt.ranges)
			res, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if res.ProtoMajor != 2 || res.StatusCode != tt.status || len(body) != tt.bytes {
				t.Fatalf("%s status=%d bytes=%d err=%v", res.Proto, res.StatusCode, len(body), err)
			}
			if tt.failure == "" && err != nil || tt.failure != "" && (err == nil || !strings.Contains(err.Error(), tt.failure)) {
				t.Fatalf("body error = %v, want %q", err, tt.failure)
			}
			if tt.status == 503 && (res.Header.Get("Content-Range") != "" || res.Header.Get("ETag") != "") {
				t.Fatalf("read error published representation headers: %v", res.Header)
			}
		})
	}
	if got := failures.Load(); got != 3 {
		t.Fatalf("reported source failures = %d, want 3", got)
	}
}

// countingReader records the size of every source read.
type countingReader struct {
	mu    sync.Mutex
	reads []int
}

func (c *countingReader) ReadAt(p []byte, off int64) (int, error) {
	c.mu.Lock()
	c.reads = append(c.reads, len(p))
	c.mu.Unlock()
	for i := range p {
		p[i] = byte((off + int64(i)) % 251)
	}
	return len(p), nil
}

// A source whose every ReadAt costs a round trip must not be read 32 KiB at a
// time, whether or not the response writer implements io.ReaderFrom.
func TestCheckedPolicyServeReadsLargeBlocks(t *testing.T) {
	const size = 5<<20 + 123
	policy := func(w http.ResponseWriter, r *http.Request, rep core.RangeRepresentation) error {
		start, length := int64(0), rep.Size
		if r.Header.Get("Range") != "" {
			start, length = 1<<20+7, 3<<20
			w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
			return rep.ServeBody(http.StatusPartialContent, start, length)
		}
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		return rep.ServeBody(http.StatusOK, start, length)
	}
	for _, tt := range []struct {
		name   string
		ranged bool
		start  int64
		length int64
	}{
		{"whole file", false, 0, size},
		{"range", true, 1<<20 + 7, 3 << 20},
	} {
		for _, readerFrom := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s readerFrom=%v", tt.name, readerFrom), func(t *testing.T) {
				src := &countingReader{}
				r := httptest.NewRequest(http.MethodGet, "/file", nil)
				if tt.ranged {
					r.Header.Set("Range", "bytes=1")
				}
				r = r.WithContext(core.WithRangeResponse(r.Context(), core.RangeResponse{Serve: policy}))
				var body bytes.Buffer
				var w http.ResponseWriter = &plainWriter{header: http.Header{}, body: &body}
				if readerFrom {
					w = &readerFromWriter{plainWriter: plainWriter{header: http.Header{}, body: &body}}
				}
				ServeChecked(w, r, "a.flac", "id", size, time.Time{}, src, nil)
				want := make([]byte, tt.length)
				(&countingReader{}).ReadAt(want, tt.start)
				if !bytes.Equal(body.Bytes(), want) {
					t.Fatalf("body mismatch: got %d bytes, want %d", body.Len(), len(want))
				}
				if max := int(tt.length/bodyBufferSize) + 1; len(src.reads) > max {
					t.Fatalf("%d source reads %v, want at most %d", len(src.reads), src.reads, max)
				}
			})
		}
	}
}

type plainWriter struct {
	header http.Header
	body   *bytes.Buffer
}

func (w *plainWriter) Header() http.Header         { return w.header }
func (w *plainWriter) WriteHeader(int)             {}
func (w *plainWriter) Write(p []byte) (int, error) { return w.body.Write(p) }

// readerFromWriter makes io.Copy hand the copy to ReadFrom, which reads in
// 32 KiB pieces from a plain source.
type readerFromWriter struct{ plainWriter }

func (w *readerFromWriter) ReadFrom(r io.Reader) (int64, error) {
	return io.CopyBuffer(struct{ io.Writer }{&w.plainWriter}, struct{ io.Reader }{r}, make([]byte, 32<<10))
}
