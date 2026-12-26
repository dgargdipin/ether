package frontendadapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/kindstream"
)

func TestMediaHandlerSurfacesArchiveUnstreamablePlainly(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	issuer := NewTicketIssuer()
	handler := NewMediaHandler(MediaDeps{
		Tickets: issuer,
		Log:     logger,
		Viewer: func(_ context.Context, id int64) (*core.Viewer, error) {
			return viewerWithLibraries(id, "Reader", core.LibraryMovies), nil
		},
		Open: func(_ context.Context, _ *core.Viewer, _ string, _ []string) (*frontend.KindMedia, error) {
			return nil, fmt.Errorf("open container: %w", core.ErrArchiveUnstreamable)
		},
	})

	token, err := issuer.Issue(StreamGrant{ViewerID: 7, ItemID: "plug:kind:item-1", Adapter: "feed"})
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, KindMediaPath+token, nil))

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", rec.Code)
	}
	if got := rec.Header().Get("X-Ether-Media-Error"); got != "playback_unavailable" {
		t.Fatalf("X-Ether-Media-Error = %q, want playback_unavailable", got)
	}
	if !strings.Contains(rec.Body.String(), frontend.PlaybackUnavailableMessage()) {
		t.Fatalf("unexpected body %q", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "temporarily unavailable") {
		t.Fatalf("body still says temporarily unavailable: %q", rec.Body.String())
	}
	if !strings.Contains(logBuf.String(), "cannot be streamed") {
		t.Fatalf("expected plain log entry, got %q", logBuf.String())
	}
}

func TestMediaHandlerKeepsPermanentRejectionStatusWithPlainMessage(t *testing.T) {
	issuer := NewTicketIssuer()
	handler := NewMediaHandler(MediaDeps{
		Tickets: issuer,
		Viewer: func(_ context.Context, id int64) (*core.Viewer, error) {
			return viewerWithLibraries(id, "Reader", core.LibraryMovies), nil
		},
		Open: func(_ context.Context, _ *core.Viewer, _ string, _ []string) (*frontend.KindMedia, error) {
			return nil, fmt.Errorf("missing volume: %w", core.ErrReleaseRejected)
		},
	})

	token, err := issuer.Issue(StreamGrant{ViewerID: 7, ItemID: "plug:kind:item-1", Adapter: "feed"})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, KindMediaPath+token, nil))

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Ether-Media-Error"); got != "playback_unavailable" {
		t.Fatalf("X-Ether-Media-Error = %q, want playback_unavailable", got)
	}
	if strings.Contains(rec.Body.String(), "temporarily unavailable") {
		t.Fatalf("body still says temporarily unavailable: %q", rec.Body.String())
	}
}

func TestMediaHandlerDefaultsEmptyMIMEToOctetStreamNeverVideo(t *testing.T) {
	issuer := NewTicketIssuer()
	payload := append([]byte{0x00, 0x00, 0x00, 0x18}, []byte("ftypisom-opaque-binary")...)
	handler := NewMediaHandler(MediaDeps{
		Tickets: issuer,
		Viewer: func(_ context.Context, id int64) (*core.Viewer, error) {
			return viewerWithLibraries(id, "Reader", core.LibraryMovies), nil
		},
		Open: func(_ context.Context, _ *core.Viewer, _ string, _ []string) (*frontend.KindMedia, error) {
			return &frontend.KindMedia{
				ReaderAt: bytes.NewReader(payload),
				Closer:   io.NopCloser(nil),
				Size:     int64(len(payload)),
				MIME:     "",
				Name:     "payload.bin",
			}, nil
		},
	})

	token, err := issuer.Issue(StreamGrant{ViewerID: 7, ItemID: "plug:kind:bin-1", Adapter: "feed"})
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, KindMediaPath+token, nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("Content-Type = %q, want application/octet-stream", got)
	}
}

func TestMediaHandlerPartScopedTicketsAndQuery(t *testing.T) {
	issuer := NewTicketIssuer()
	var wholeOpens int
	var partOpens []int

	handler := NewMediaHandler(MediaDeps{
		Tickets: issuer,
		Viewer: func(_ context.Context, id int64) (*core.Viewer, error) {
			return viewerWithLibraries(id, "Reader", core.LibraryMovies), nil
		},
		Open: func(_ context.Context, _ *core.Viewer, _ string, _ []string) (*frontend.KindMedia, error) {
			wholeOpens++
			data := []byte("whole-item")
			return &frontend.KindMedia{
				ReaderAt: bytes.NewReader(data),
				Closer:   io.NopCloser(nil),
				Size:     int64(len(data)),
				MIME:     "application/octet-stream",
				Name:     "whole.bin",
			}, nil
		},
		OpenPart: func(_ context.Context, _ *core.Viewer, _ string, partIndex int, _ []string) (*frontend.KindMedia, error) {
			partOpens = append(partOpens, partIndex)
			data := []byte(fmt.Sprintf("part-%d", partIndex))
			return &frontend.KindMedia{
				ReaderAt: bytes.NewReader(data),
				Closer:   io.NopCloser(nil),
				Size:     int64(len(data)),
				MIME:     "application/octet-stream",
				Name:     fmt.Sprintf("part-%d.bin", partIndex),
			}, nil
		},
	})

	unpinned, err := issuer.Issue(StreamGrant{ViewerID: 7, ItemID: "plug:kind:multi", Adapter: "feed"})
	if err != nil {
		t.Fatal(err)
	}
	// Whole-item open when no part is specified.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, KindMediaPath+unpinned, nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "whole-item" || wholeOpens != 1 {
		t.Fatalf("whole open: code=%d body=%q opens=%d", rec.Code, rec.Body.String(), wholeOpens)
	}
	// ?part=2 on unpinned ticket opens part 2.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, KindMediaPath+unpinned+"?part=2", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "part-2" {
		t.Fatalf("query part=2: code=%d body=%q", rec.Code, rec.Body.String())
	}
	// Malformed or negative ?part returns 400 invalid_part.
	for _, bad := range []string{"-1", "abc"} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, KindMediaPath+unpinned+"?part="+bad, nil))
		if rec.Code != http.StatusBadRequest || rec.Header().Get("X-Ether-Media-Error") != "invalid_part" {
			t.Fatalf("query part=%s: code=%d hdr=%q body=%s", bad, rec.Code, rec.Header().Get("X-Ether-Media-Error"), rec.Body.String())
		}
	}

	// Part-scoped ticket serves only its bound part.
	part1 := 1
	pinned, err := issuer.Issue(StreamGrant{ViewerID: 7, ItemID: "plug:kind:multi", Adapter: "feed", PartIndex: &part1})
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, KindMediaPath+pinned, nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "part-1" {
		t.Fatalf("pinned ticket: code=%d body=%q", rec.Code, rec.Body.String())
	}
	// Conflicting ?part=0 on a ticket pinned to part 1 is rejected with 404 ticket_invalid.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, KindMediaPath+pinned+"?part=0", nil))
	if rec.Code != http.StatusNotFound || rec.Header().Get("X-Ether-Media-Error") != "ticket_invalid" {
		t.Fatalf("conflicting part query: code=%d hdr=%q body=%s", rec.Code, rec.Header().Get("X-Ether-Media-Error"), rec.Body.String())
	}
}

func TestMediaHandlerPreparingReturns503RetryAfterWhileNoSourceStays409(t *testing.T) {
	for _, tc := range []struct {
		name       string
		openErr    error
		wantStatus int
		wantCode   string
		wantRetry  string
	}{
		{
			name:       "preparing with explicit retryAfter",
			openErr:    &core.PreparingError{RetryAfter: 7 * time.Second},
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "preparing",
			wantRetry:  "7",
		},
		{
			name:       "preparing sentinel defaults to 5s",
			openErr:    core.ErrPreparing,
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "preparing",
			wantRetry:  "5",
		},
		{
			name:       "preparing wrapping queued download stays 503 preparing",
			openErr:    &core.PreparingError{RetryAfter: 5 * time.Second, Err: &core.UncachedError{Err: core.ErrDownloadQueued}},
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "preparing",
			wantRetry:  "5",
		},
		{
			name:       "real no_source stays 409",
			openErr:    core.ErrNotAvailable,
			wantStatus: http.StatusConflict,
			wantCode:   "no_source",
			wantRetry:  "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issuer := NewTicketIssuer()
			handler := NewMediaHandler(MediaDeps{
				Tickets: issuer,
				Viewer: func(_ context.Context, id int64) (*core.Viewer, error) {
					return viewerWithLibraries(id, "Reader", core.LibraryMovies), nil
				},
				Open: func(_ context.Context, _ *core.Viewer, _ string, _ []string) (*frontend.KindMedia, error) {
					return nil, tc.openErr
				},
			})
			token, err := issuer.Issue(StreamGrant{ViewerID: 7, ItemID: "plug:kind:item", Adapter: "feed"})
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, KindMediaPath+token, nil))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if got := rec.Header().Get("Retry-After"); got != tc.wantRetry {
				t.Fatalf("Retry-After = %q, want %q", got, tc.wantRetry)
			}
			if got := rec.Header().Get("X-Ether-Media-Error"); got != tc.wantCode {
				t.Fatalf("X-Ether-Media-Error = %q, want %q", got, tc.wantCode)
			}
			var wire struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil || wire.Error.Code != tc.wantCode {
				t.Fatalf("json body = %s, err = %v, want code %q", rec.Body.String(), err, tc.wantCode)
			}
		})
	}
}

func TestMediaHandlerSourceScopedTickets(t *testing.T) {
	issuer := NewTicketIssuer()
	var (
		wholeOpens  int
		sourceCalls []struct {
			part   *int
			source string
		}
	)
	handler := NewMediaHandler(MediaDeps{
		Tickets: issuer,
		Viewer: func(_ context.Context, id int64) (*core.Viewer, error) {
			return viewerWithLibraries(id, "Reader", core.LibraryMovies), nil
		},
		Open: func(_ context.Context, _ *core.Viewer, _ string, _ []string) (*frontend.KindMedia, error) {
			wholeOpens++
			data := []byte("default-source")
			return &frontend.KindMedia{
				ReaderAt: bytes.NewReader(data),
				Closer:   io.NopCloser(nil),
				Size:     int64(len(data)),
				MIME:     "application/octet-stream",
				Name:     "default.bin",
			}, nil
		},
		OpenSource: func(_ context.Context, _ *core.Viewer, _ string, partIndex *int, source string, fallback bool, _ []string) (*frontend.KindMedia, error) {
			var pCopy *int
			if partIndex != nil {
				v := *partIndex
				pCopy = &v
			}
			sourceCalls = append(sourceCalls, struct {
				part   *int
				source string
			}{part: pCopy, source: source})
			if source == "missing" {
				return nil, core.ErrNotAvailable
			}
			body := "src:" + source
			if partIndex != nil {
				body += fmt.Sprintf("#part:%d", *partIndex)
			}
			data := []byte(body)
			return &frontend.KindMedia{
				ReaderAt: bytes.NewReader(data),
				Closer:   io.NopCloser(nil),
				Size:     int64(len(data)),
				MIME:     "application/octet-stream",
				Name:     source + ".bin",
			}, nil
		},
	})

	// Blank or control-char source grants are refused at Issue time.
	if _, err := issuer.Issue(StreamGrant{ViewerID: 7, ItemID: "plug:kind:book", Adapter: "feed", Source: "   "}); err == nil {
		t.Fatal("blank source accepted")
	}
	if _, err := issuer.Issue(StreamGrant{ViewerID: 7, ItemID: "plug:kind:book", Adapter: "feed", Source: "bad\nid"}); err == nil {
		t.Fatal("control char source accepted")
	}

	// Source-scoped ticket fails Validate / ValidatePart / wrong source, succeeds ValidateScope.
	srcTok, err := issuer.Issue(StreamGrant{ViewerID: 7, ItemID: "plug:kind:book", Adapter: "feed", Source: "pdf"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := issuer.Validate(srcTok, 7, "plug:kind:book", "feed"); err != ErrTicketInvalid {
		t.Fatalf("Validate on source-scoped ticket = %v, want ErrTicketInvalid", err)
	}
	if _, err := issuer.ValidateScope(srcTok, 7, "plug:kind:book", "feed", nil, "epub"); err != ErrTicketInvalid {
		t.Fatalf("ValidateScope wrong source = %v, want ErrTicketInvalid", err)
	}
	if _, err := issuer.ValidateScope(srcTok, 7, "plug:kind:book", "feed", nil, "pdf"); err != nil {
		t.Fatalf("ValidateScope exact source = %v", err)
	}

	// Serving a source-scoped ticket dispatches to OpenSource; a ?source= query param cannot override it.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, KindMediaPath+srcTok+"?source=epub", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "src:pdf" {
		t.Fatalf("source-scoped serve: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// An unscoped ticket ignores ?source= query parameters and opens the default source.
	unscopedTok, err := issuer.Issue(StreamGrant{ViewerID: 7, ItemID: "plug:kind:book", Adapter: "feed"})
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, KindMediaPath+unscopedTok+"?source=pdf", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "default-source" || wholeOpens != 1 {
		t.Fatalf("unscoped with ?source query: code=%d body=%q wholeOpens=%d", rec.Code, rec.Body.String(), wholeOpens)
	}

	// Ticket carrying both partIndex and source passes both, and rejects conflicting ?part=.
	part2 := 2
	bothTok, err := issuer.Issue(StreamGrant{ViewerID: 7, ItemID: "plug:kind:book", Adapter: "feed", PartIndex: &part2, Source: "hd"})
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, KindMediaPath+bothTok, nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "src:hd#part:2" {
		t.Fatalf("part+source serve: code=%d body=%q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, KindMediaPath+bothTok+"?part=0", nil))
	if rec.Code != http.StatusNotFound || rec.Header().Get("X-Ether-Media-Error") != "ticket_invalid" {
		t.Fatalf("conflicting ?part on part+source ticket: code=%d hdr=%q", rec.Code, rec.Header().Get("X-Ether-Media-Error"))
	}

	// Absent source returns 409 no_source.
	missTok, err := issuer.Issue(StreamGrant{ViewerID: 7, ItemID: "plug:kind:book", Adapter: "feed", Source: "missing"})
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, KindMediaPath+missTok, nil))
	if rec.Code != http.StatusConflict || rec.Header().Get("X-Ether-Media-Error") != "no_source" {
		t.Fatalf("missing source serve: code=%d hdr=%q", rec.Code, rec.Header().Get("X-Ether-Media-Error"))
	}
}

func TestMediaHandlerIsolatesActiveDocuments(t *testing.T) {
	body := []byte("document")
	for _, size := range []int64{0, int64(len(body))} {
		for _, mimeType := range []string{"TEXT/HTML; charset=utf-8", "image/svg+xml", "application/xhtml+xml"} {
			rec := httptest.NewRecorder()
			(&MediaHandler{}).serve(rec, httptest.NewRequest(http.MethodGet, "/", nil), &frontend.KindMedia{
				ReaderAt: bytes.NewReader(body), Size: size, MIME: mimeType,
			}, "plug:kind:active")
			headers := rec.Result().Header
			if headers.Get("Content-Type") != "application/octet-stream" ||
				headers.Get("Content-Disposition") != "attachment" ||
				headers.Get("Content-Security-Policy") != "sandbox" ||
				headers.Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("media %q (size %d) returned %v", mimeType, size, headers)
			}
		}
	}
}

func TestMediaHandlerRangeReplicas(t *testing.T) {
	payload := make([]byte, 768<<10)
	for i := range payload {
		payload[i] = byte(i ^ (i >> 13))
	}
	modified := time.Unix(1_700_000_000, 0)
	for _, tc := range []struct {
		name        string
		connections int
		probeETag   string
		replicaETag string
		replicaSize int
		wantError   string
	}{
		{"default connections", 0, `"v1"`, `"v1"`, len(payload), ""},
		{"matching strong ETag", 6, `"v1"`, `"v1"`, len(payload), ""},
		{"different ETag", 6, `"v1"`, `"v2"`, len(payload), "range validator changed"},
		{"different total", 6, `"v1"`, `"v1"`, len(payload) - 1, "incorrect range interval, size, or encoding"},
		{"matching Last-Modified", 6, "", "", len(payload), "range response URL could not be validated"},
		{"malformed ETag", 6, `"v1", "v2"`, `"v1", "v2"`, len(payload), "range response URL could not be validated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var replicaReads atomic.Int32
			serve := func(etag string, size int) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("ETag", etag)
					// Exercise Ether's validation even if a replica ignores If-Range.
					r.Header.Del("If-Range")
					http.ServeContent(w, r, "media.bin", modified, bytes.NewReader(payload[:size]))
				}
			}
			replica := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				replicaReads.Add(1)
				serve(tc.replicaETag, tc.replicaSize)(w, r)
			}))
			defer replica.Close()
			probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "bytes=0-511" {
					http.Redirect(w, r, replica.URL+"/media.bin", http.StatusFound)
					return
				}
				serve(tc.probeETag, len(payload))(w, r)
			}))
			defer probe.Close()
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				target := replica.URL
				if r.Header.Get("Range") == "bytes=0-511" {
					target = probe.URL
				}
				http.Redirect(w, r, target+"/media.bin", http.StatusFound)
			}))
			defer origin.Close()

			var logs bytes.Buffer
			handler := NewMediaHandler(MediaDeps{
				Tickets: NewTicketIssuer(),
				Log:     slog.New(slog.NewTextHandler(&logs, nil)),
				Viewer: func(_ context.Context, id int64) (*core.Viewer, error) {
					return viewerWithLibraries(id, "Reader", core.LibraryMovies), nil
				},
				Open: func(ctx context.Context, _ *core.Viewer, _ string, _ []string) (*frontend.KindMedia, error) {
					src, err := kindstream.Open(ctx, core.PlayableSource{
						Pattern: "range", URL: origin.URL, Connections: tc.connections, MIME: "application/octet-stream",
					}, kindstream.Deps{HTTP: origin.Client()})
					if err != nil {
						return nil, err
					}
					return &frontend.KindMedia{ReaderAt: src, Closer: src, Size: src.Size(), Name: src.Name(), MIME: src.MIME()}, nil
				},
			})
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Range", "bytes=1024-525311")
			rec := httptest.NewRecorder()
			handler.ServeGrant(rec, req, StreamGrant{ViewerID: 7, ItemID: "plug:kind:range", Adapter: "feed"})

			if rec.Code != http.StatusPartialContent {
				t.Fatalf("status = %d, want 206", rec.Code)
			}
			if tc.wantError != "" {
				if rec.Body.Len() != 0 || !strings.Contains(logs.String(), tc.wantError) ||
					!strings.Contains(logs.String(), "offset=1024") {
					t.Fatalf("body length = %d, log = %q", rec.Body.Len(), logs.String())
				}
				return
			}
			if logs.Len() != 0 {
				t.Fatalf("unexpected log: %s", logs.String())
			}
			if !bytes.Equal(rec.Body.Bytes(), payload[1024:525312]) {
				t.Fatalf("body length = %d, want 524288 matching bytes", rec.Body.Len())
			}
			if tc.connections > 1 && replicaReads.Load() < 6 {
				t.Fatalf("replica reads = %d, expected parallel range reads", replicaReads.Load())
			}
		})
	}
}

func TestRawTicketCountsOnlyDeliveredBodyBytes(t *testing.T) {
	for _, tc := range []struct {
		name, method, byteRange, source string
		wait                            time.Duration
		status, bytes                   int
	}{
		{name: "strict source", method: http.MethodGet, byteRange: "bytes=1-3", source: "selected", status: 206, bytes: 3},
		{name: "wait ticket", method: http.MethodGet, wait: time.Second, status: 200, bytes: 5},
		{name: "HEAD", method: http.MethodHead, source: "selected", status: 200},
		{name: "invalid range", method: http.MethodGet, byteRange: "bytes=10-11", source: "selected", status: 416},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issuer := NewTicketIssuer()
			token, err := issuer.Issue(StreamGrant{ViewerID: 7, ItemID: "pk:fixture:video:one", Adapter: "fixture", Source: tc.source, Wait: tc.wait})
			if err != nil {
				t.Fatal(err)
			}
			open := func(context.Context, *core.Viewer, string, []string) (*frontend.KindMedia, error) {
				return &frontend.KindMedia{ReaderAt: strings.NewReader("media"), Closer: io.NopCloser(strings.NewReader("")), Size: 5}, nil
			}
			var bytes, closes int
			h := NewMediaHandler(MediaDeps{
				Tickets: issuer,
				Viewer:  func(context.Context, int64) (*core.Viewer, error) { return &core.Viewer{ID: 7}, nil },
				Open:    open,
				OpenSource: func(ctx context.Context, v *core.Viewer, item string, _ *int, source string, fallback bool, accept []string) (*frontend.KindMedia, error) {
					if source != tc.source || fallback {
						t.Fatalf("strict source changed: %q, fallback %v", source, fallback)
					}
					return open(ctx, v, item, accept)
				},
				PrepareTicket: func(context.Context, *core.Viewer, StreamGrant, string, []string) (*PreparedTicket, error) {
					t.Fatal("raw request unexpectedly entered shared range playback")
					return nil, nil
				},
				TrackRawTicket: func(context.Context, *core.Viewer, StreamGrant, string, []string, *frontend.KindMedia) func() *RawTicketDelivery {
					return func() *RawTicketDelivery {
						return &RawTicketDelivery{
							Bytes: func(n int) { bytes += n },
							Close: func() { closes++ },
							Live:  func() bool { return true },
						}
					}
				},
			})
			req := httptest.NewRequest(tc.method, KindMediaPath+token, nil)
			req.Header.Set("Range", tc.byteRange)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status || bytes != tc.bytes || (closes == 1) != (bytes > 0) {
				t.Fatalf("status=%d, delivered=%d, closes=%d", rec.Code, bytes, closes)
			}
		})
	}
}
