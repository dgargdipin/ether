package plex

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func TestTracePlaybackLogsHLSRequestsOnly(t *testing.T) {
	var logs bytes.Buffer
	s := &Server{
		log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
		d:   Deps{TracePlayback: true},
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("0123456789ab"))
	})
	handler := s.requestLog(next)
	req := httptest.NewRequest(http.MethodGet, "/video/:/transcode/universal/session/abc/base/00039.mkv?X-Plex-Token=secret&offset=153", nil)
	req.Header.Set("Range", "bytes=0-")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "0123456789ab" {
		t.Fatalf("response %d %q", rec.Code, rec.Body.String())
	}
	line := logs.String()
	for _, want := range []string{
		"hls request",
		"method=GET",
		"path=/video/:/transcode/universal/session/abc/base/00039.mkv",
		"offset=153",
		"%5Bredacted-key%5D=%5Bredacted%5D",
		`range="bytes=0-"`,
		"status=206",
		"bytes=12",
		"duration=",
	} {
		if !bytes.Contains(logs.Bytes(), []byte(want)) {
			t.Fatalf("log missing %q:\n%s", want, line)
		}
	}
	if bytes.Contains(logs.Bytes(), []byte("secret")) || bytes.Contains(logs.Bytes(), []byte("X-Plex-Token")) {
		t.Fatal(line)
	}
	logs.Reset()
	other := httptest.NewRecorder()
	handler.ServeHTTP(other, httptest.NewRequest(http.MethodGet, "/library/sections", nil))
	if bytes.Contains(logs.Bytes(), []byte("hls request")) {
		t.Fatal(logs.String())
	}
}

func TestUnauthorizedLogThrottlePreservesWire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := make(frontendtest.LogLines, 102)
		s := &Server{log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})).With("frontend", "plex")}
		s.startUnauthorizedSummary()
		defer s.unauthorized.Load().Close()
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Test", "unchanged")
			writeHTTPError(w, http.StatusUnauthorized)
		})
		handler := s.requestLog(next)
		control := httptest.NewRecorder()
		next.ServeHTTP(control, httptest.NewRequest("GET", "/", nil))
		var wg sync.WaitGroup
		for n := 0; n < 100; n++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := httptest.NewRequest("GET", "/library/sections?X-Plex-Token=secret&password=secret", nil)
				r.Header.Set("Authorization", "Bearer header-secret")
				r.Header.Set("X-Plex-Token", "header-secret")
				r.Header.Set("User-Agent", "Plex test client")
				got := httptest.NewRecorder()
				handler.ServeHTTP(got, r)
				if got.Code != control.Code || got.Body.String() != control.Body.String() || !reflect.DeepEqual(got.Header(), control.Header()) {
					t.Error("wire changed")
				}
			}()
		}
		wg.Wait()
		synctest.Wait()
		if len(logs) != 100 {
			t.Fatalf("got %d request logs before the window closed, want 100", len(logs))
		}
		var debug strings.Builder
		for range 100 {
			debug.WriteString(<-logs)
		}
		out := debug.String()
		if strings.Count(out, "request unauthorized") != 100 || strings.Contains(out, "level=WARN") {
			t.Fatal(out)
		}
		for _, want := range []string{"method=GET", "path=/library/sections", "params=X-Plex-Token,password", "Plex test client", "peer=192.0.2.1"} {
			if !strings.Contains(out, want) {
				t.Fatalf("log missing %q: %s", want, out)
			}
		}
		summary := <-logs
		synctest.Wait()
		if len(logs) != 0 || !strings.Contains(summary, "level=WARN") ||
			strings.Contains(summary, "frontend=plex frontend=plex") ||
			!strings.Contains(summary, "100 unauthorized requests from 1 address in the last minute") ||
			strings.Contains(out+summary, "secret") {
			t.Fatal(out + summary)
		}
	})
}
