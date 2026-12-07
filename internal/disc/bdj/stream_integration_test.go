package bdj

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/disc/bdj/stream"
)

func TestBundledSidecarStream(t *testing.T) {
	bundle, folder := os.Getenv("ETHER_BDJ_TEST_BUNDLE"), os.Getenv("ETHER_BDJ_TEST_DISC")
	if bundle == "" || folder == "" {
		t.Skip("set ETHER_BDJ_TEST_BUNDLE and ETHER_BDJ_TEST_DISC for the Xlet stream integration")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("FFmpeg is required for the Xlet stream integration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var h http.Handler
	navigationChanged := make(chan struct{}, 1)
	engine := stream.NewEngine(
		Factory(Config{Bundle: bundle}),
		stream.WithFFmpegPath(ffmpeg),
		stream.WithHWAccel("none"),
	)
	defer engine.Close()
	state, err := engine.Start(ctx, disc.Disc{
		Format: disc.BDJ, Context: ctx, Source: fixtureFolder(folder),
		Request: disc.DiscSessionRequest{
			Start: "firstPlay", Viewport: disc.Viewport{Width: 320, Height: 180}, Pointer: true,
		},
		Notify: func() {
			select {
			case navigationChanged <- struct{}{}:
			default:
			}
		},
		Stream: func(handler http.Handler) (string, error) {
			h = http.StripPrefix("/fixture", handler)
			return "/fixture/", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if state.Mode != disc.Stream || state.Stream == nil || h == nil {
		t.Fatalf("expected mounted BD-J stream, got %q", state.Mode)
	}
	get := func(name string) []byte {
		t.Helper()
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequestWithContext(ctx, http.MethodGet, "/fixture/"+name, nil))
		if r.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d", name, r.Code)
		}
		return r.Body.Bytes()
	}
	waitColor := func(channel int) {
		t.Helper()
		var checked string
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				t.Fatalf("no encoded fixture pixel dominated by RGB channel %d", channel)
			case <-ticker.C:
			}
			var init, segment string
			for _, line := range strings.Split(string(get("index.m3u8")), "\n") {
				if value, ok := strings.CutPrefix(line, `#EXT-X-MAP:URI="`); ok {
					init = strings.TrimSuffix(value, `"`)
				}
				if init != "" && strings.HasPrefix(line, "seg-") && strings.HasSuffix(line, ".m4s") {
					segment = line
				}
			}
			if segment == "" || segment == checked {
				continue
			}
			checked = segment
			media := append(get(init), get(segment)...)
			cmd := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-i", "pipe:0",
				"-frames:v", "1", "-f", "rawvideo", "-pix_fmt", "rgb24", "-threads", "1", "pipe:1")
			cmd.Stdin = bytes.NewReader(media)
			image, err := cmd.Output()
			w, height := state.Stream.Width, state.Stream.Height
			if err != nil || len(image) != w*height*3 {
				t.Fatalf("decode fixture frame (%d bytes): %v", len(image), err)
			}
			// Sample the solid part of the Xlet panel above the scaled text glyphs.
			i := (height/50*w + w/16) * 3
			pixel := image[i : i+3]
			if pixel[channel] > 180 && pixel[(channel+1)%3] < 65 && pixel[(channel+2)%3] < 65 {
				return
			}
		}
	}
	waitColor(2) // blue on first play
	// Graphics-only Xlets can paint before the navigation gate settles.
	for !engine.Session().State().NavigationReady {
		select {
		case <-navigationChanged:
		case <-ctx.Done():
			t.Fatalf("fixture navigation did not become ready: %v", ctx.Err())
		}
	}
	if _, err := engine.Input(ctx, disc.DiscInput{Action: "key", Key: "up"}); err != nil {
		t.Fatal(err)
	}
	waitColor(1) // green after the real Xlet receives the key
}
