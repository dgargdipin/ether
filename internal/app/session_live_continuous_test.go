package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestLiveContinuousFallbackRedirectStaysRelative(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:4\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4,\nseg0.m4s\n")
		case "/init.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = io.WriteString(w, "ftypinit")
		case "/seg0.m4s":
			w.Header().Set("Content-Type", "video/iso.segment")
			_, _ = io.WriteString(w, "moofmdat")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	db := store.OpenTest(t)
	service, err := livetv.New(livetv.Options{DB: db, HTTPClient: upstream.Client()})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	channel, err := service.SaveChannel(context.Background(), livetv.Channel{
		Name:      "HEVC fMP4",
		Number:    "404",
		Kind:      "iptv",
		Enabled:   true,
		StreamURL: upstream.URL + "/live.m3u8",
	})
	if err != nil {
		t.Fatal(err)
	}

	viewer := &core.Viewer{ID: 1}
	info, err := service.Tune(context.Background(), viewer, channel.ID, core.ClientCaps{ClientID: "xtream-test"})
	if err != nil {
		t.Fatal(err)
	}

	adapter := sessionLive{service: service}

	// Simulate lazyStreams rewriting r.URL.Path to the internal broker path while
	// passing base="./". Redirect must stay relative and never leak /sessions/media/.
	lazyW := httptest.NewRecorder()
	lazyR := httptest.NewRequest(http.MethodGet, "/sessions/media/broker-id/secret-grant/live/stream.ts", nil)
	adapter.Serve(lazyW, lazyR, viewer, info.ID, "stream.ts", "./")
	if lazyW.Code != http.StatusTemporaryRedirect {
		t.Fatalf("lazy fallback status = %d, want 307", lazyW.Code)
	}
	if got := lazyW.Header().Get("Location"); got != "index.m3u8" || strings.Contains(got, "/sessions/media/") {
		t.Fatalf("lazy fallback Location = %q, want relative %q", got, "index.m3u8")
	}

	// Direct broker callers pass their public liveBase prefix and receive the
	// sibling playlist under that base.
	directBase := "/sessions/media/broker-id/secret-grant/live/"
	directW := httptest.NewRecorder()
	directR := httptest.NewRequest(http.MethodGet, directBase+"stream.ts", nil)
	adapter.Serve(directW, directR, viewer, info.ID, "stream.ts", directBase)
	if directW.Code != http.StatusTemporaryRedirect {
		t.Fatalf("direct fallback status = %d, want 307", directW.Code)
	}
	if got := directW.Header().Get("Location"); got != directBase+"index.m3u8" {
		t.Fatalf("direct fallback Location = %q, want %q", got, directBase+"index.m3u8")
	}
}
