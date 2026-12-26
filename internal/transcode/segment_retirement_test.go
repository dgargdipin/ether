package transcode

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type observeSegmentWriter struct {
	http.ResponseWriter
	onWrite func()
}

func (w observeSegmentWriter) Write(p []byte) (int, error) {
	w.onWrite()
	return w.ResponseWriter.Write(p)
}

func TestSegmentDeliveryHoldsEncoderRetirementUntilFileCloses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "00071.mkv")
	if err := os.WriteFile(path, []byte("segment"), 0o600); err != nil {
		t.Fatal(err)
	}
	lifetime := &encoderLifetime{}
	s := &Session{container: ContainerMatroska, encoder: lifetime}
	r := httptest.NewRequest(http.MethodGet, "/segment", nil)
	r.Header.Set("Range", "bytes=0-")
	rec := httptest.NewRecorder()
	w := observeSegmentWriter{rec, func() {
		if lifetime.work != 1 {
			t.Error("cleanup can proceed while an open file is still being written")
		}
	}}
	files := []segmentComponent{{index: 71, path: path}}
	s.mu.Lock()
	if !s.serveFilesLocked(w, r, files, 0, 71) || rec.Code != http.StatusPartialContent || rec.Body.String() != "segment" {
		t.Fatalf("segment delivery: %d %q", rec.Code, rec.Body.String())
	}
	if lifetime.work != 0 {
		t.Fatal("segment delivery did not release its work ticket")
	}
	lifetime.sealed = true
	late := httptest.NewRecorder()
	s.mu.Lock()
	if !s.serveFilesLocked(late, r, files, 0, 71) || late.Code != http.StatusGone {
		t.Fatalf("sealed output still accepted a file read: %d", late.Code)
	}
}

func TestStartupEvidenceRequiresACompleteMediaSegment(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		segment      int
		full         bool
		bytes        int64
		want         bool
	}{
		{name: "init", method: http.MethodGet, segment: InitSegment, full: true, bytes: 1024},
		{name: "truncated media", method: http.MethodGet, bytes: 512, full: true},
		{name: "partial range", method: http.MethodGet, bytes: 1024},
		{name: "head", method: http.MethodHead, bytes: 1024, full: true},
		{name: "complete media", method: http.MethodGet, bytes: 1024, full: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Session{}
			delivered := false
			r := httptest.NewRequest(tc.method, "/segment", nil)
			r = r.WithContext(core.WithStartupSegment(r.Context(), func() { delivered = true }))
			s.completeSegmentDelivery(r, nil, 0, tc.segment, segmentDeliveryResult{
				status: http.StatusOK, expected: 1024, accepted: tc.bytes, completeMedia: tc.full,
			}, false)
			if delivered != tc.want {
				t.Fatalf("startup segment delivered = %v, want %v", delivered, tc.want)
			}
		})
	}
}
