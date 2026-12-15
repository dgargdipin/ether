package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestRouteShapeHidesIdentifiersAndTokens(t *testing.T) {
	for path, want := range map[string]string{
		"/library/metadata/1000000000000603/children":       "/library/metadata/:id/children",
		"/stremio/eg1_c29tZWxvbmdzZWNyZXQ123/manifest.json": "/stremio/:token/manifest.json",
		"/Items/4e0f0a56014b4883889b7e9465f03462":           "/Items/:id",
		"/hubs/search":                "/hubs/search",
		"/":                           "/",
		"/live/alice/hunter2/123.ts":  "/live/:user/:secret/:id",
		"/movie/alice/hunter2/42.mkv": "/movie/:user/:secret/:id",
		"/series/alice/hunter2/7.mp4": "/series/:user/:secret/:id",
		"/timeshift/alice/hunter2/60/2026-01-01:10-00/5.ts": "/timeshift/:user/:secret/:rest",
		"/image/abc":      "/image/:secret",
		"/player_api.php": "/player_api.php",
		"/webdav/movies/Some Title (2020)/Some Title.mkv": "/webdav/movies/:path",
		"/webdav/movies":                                           "/webdav/movies",
		"/a/b/c/d/e/f":                                             "/a/b/c/d/:rest",
		"/xtream/live/alice/hunter2/1.ts":                          "/xtream/live/:user/:secret/:id",
		"/xtream/movie/alice/hunter2/1.mkv":                        "/xtream/movie/:user/:secret/:id",
		"/xtream/series/alice/hunter2/1.mp4":                       "/xtream/series/:user/:secret/:id",
		"/xtream/timeshift/alice/hunter2/60/2026-01-01:10-00/1.ts": "/xtream/timeshift/:user/:secret/:rest",
		"/xtream/image/abc":                                        "/xtream/image/:secret",
		"/xtream/player_api.php":                                   "/xtream/player_api.php",
		"/xtream":                                                  "/xtream",
		"/m3u/image/abc":                                           "/m3u/image/:secret",
		"/stremio/image/abc":                                       "/stremio/image/:secret",
		"/stremio/abc/manifest.json":                               "/stremio/:token/manifest.json",
		"/vela/themes/abc/theme.mp3":                               "/vela/themes/:secret/theme.mp3",
		"/vela/images/abc":                                         "/vela/images/:secret",
		"/emby/Auth/Keys/abc/Delete":                               "/emby/Auth/Keys/:key/Delete",
		"/jellyfin/Auth/Keys/abc":                                  "/jellyfin/Auth/Keys/:key",
	} {
		if got := routeShape(path); got != want {
			t.Errorf("routeShape(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestRouteShapeNeverExportsQueryCredentials(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/player_api.php?username=alice&password=hunter2", nil)
	got := routeShape(r.URL.Path)
	if got != "/player_api.php" || strings.Contains(got, "hunter2") || strings.Contains(got, "alice") {
		t.Fatalf("routeShape = %q", got)
	}
}

func TestPerfObserverTracesAndLogsChattyRequests(t *testing.T) {
	trace := filepath.Join(t.TempDir(), "trace.jsonl")
	t.Setenv(PerfTraceEnv, trace)
	db, err := store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "perf.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var logs bytes.Buffer
	p := newPerfObserver(slog.New(slog.NewTextHandler(&logs, nil)))
	defer store.CaptureCallSites(false)
	h := p.wrap("plex", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := 1
		if r.URL.Path == "/chatty" {
			n = perfChattyQueries + 1
		}
		for range n {
			var one int
			if err := db.QueryRowContext(r.Context(), `SELECT 1`).Scan(&one); err != nil {
				t.Error(err)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	for _, path := range []string{"/quiet", "/chatty"} {
		method := http.MethodGet
		if path == "/quiet" {
			method = http.MethodHead
		}
		req := httptest.NewRequest(method, path+"?X-Plex-Token=secret", nil)
		req.Header.Set(PerfTagHeader, "tag"+path)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	p.close()

	f, err := os.Open(trace)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var recs []PerfTraceRecord
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var rec PerfTraceRecord
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatal(err)
		}
		recs = append(recs, rec)
	}
	if len(recs) != 2 || recs[0].Tag != "tag/quiet" || recs[0].Queries != 1 || recs[0].Rows != 1 || recs[0].Status != 200 || recs[1].Queries != perfChattyQueries+1 {
		t.Fatalf("trace = %+v", recs)
	}
	if len(recs[0].Statements) != 1 || !strings.Contains(recs[0].Statements[0].Site, "perf_observe_test.go") {
		t.Fatalf("statement breakdown = %+v", recs[0].Statements)
	}
	out := logs.String()
	if !strings.Contains(out, "request over performance budget") || !strings.Contains(out, "route=/chatty") || strings.Contains(out, "route=/quiet") {
		t.Fatalf("budget log = %s", out)
	}
	if strings.Contains(out, "secret") {
		t.Fatal("budget log carries the request's token")
	}
}

// Blocking hydration preserves request values after the HTTP handler gives up
// waiting. Its database work must finish before the measured trace is frozen.
func TestPerfObserverRetainsLateRequestWork(t *testing.T) {
	trace := filepath.Join(t.TempDir(), "late.jsonl")
	t.Setenv(PerfTraceEnv, trace)
	db, err := store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "late.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p := newPerfObserver(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	defer p.close()
	defer store.CaptureCallSites(false)
	release, done := make(chan struct{}), make(chan struct{})
	var released sync.Once
	var queryErr error
	finish := func() { released.Do(func() { close(release) }); <-done }
	// Also release/join the worker if the observer stops invoking the hook.
	defer finish()
	p.settleTrace = func(context.Context) { finish() }
	handler := p.wrap("plex", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Same retained values as catalog.startHydration's blocking path. The
		// barrier represents a fetch still running when its wait expires.
		ctx := context.WithoutCancel(r.Context())
		go func() {
			<-release
			var one int
			queryErr = db.QueryRowContext(ctx, "SELECT 1").Scan(&one)
			close(done)
		}()
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/late", nil)
	req.Header.Set(PerfTagHeader, "late")
	handler.ServeHTTP(httptest.NewRecorder(), req)
	finish()
	if queryErr != nil {
		t.Fatal(queryErr)
	}
	p.close()
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	var rec PerfTraceRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Queries != 1 || rec.Rows != 1 {
		t.Fatalf("late request work lost: queries=%d rows=%d", rec.Queries, rec.Rows)
	}
}

func TestStreamingResponseClassifiesLiveSoftSubtitles(t *testing.T) {
	cases := []struct {
		ct, path string
		want     bool
	}{
		{"text/x-ssa", "/subtitles/:/transcode/universal/start", true},
		{"application/x-subrip", "/subtitles/:/transcode/universal/start", true},
		{"text/vtt", "/video/:/transcode/universal/subtitles", true},
		{"application/x-subrip", "/library/streams/123", false},
		{"application/json", "/subtitles/:/transcode/universal/start", false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if got := streamingResponse(tc.ct, req); got != tc.want {
			t.Errorf("streamingResponse(%q, %q) = %v, want %v", tc.ct, tc.path, got, tc.want)
		}
	}
}
