package transcode

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestManagerExtractStill(t *testing.T) {
	hdrInfo := core.MediaInfo{
		Container: "mpegts",
		Duration:  2 * time.Hour,
		Streams: []core.StreamInfo{
			{
				Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160,
				ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", ColorSpace: "bt2020nc",
			},
			{Index: 1, Type: "audio", Codec: "truehd", Channels: 8},
		},
	}

	t.Run("extracts tone-mapped SDR JPEG past fade-in offset and caps resolution", func(t *testing.T) {
		r := newFakeRunner()
		var gotArgs [][]string
		r.runFunc = func(_ context.Context, cmd Command) error {
			gotArgs = append(gotArgs, slices.Clone(cmd.Args))
			_, err := cmd.Stdout.Write([]byte("\xff\xd8fake-jpeg\xff\xd9"))
			return err
		}
		m := (&Manager{runner: r}).setTestState(hardwareState{
			ffmpeg: "ffmpeg",
			feat: features{
				filters: map[string]bool{"tonemapx": true},
			},
		})

		ct, data, err := m.ExtractStill(t.Context(), "http://127.0.0.1:12345/menu.m2ts", hdrInfo, 126208*time.Millisecond, 1280, 720)
		if err != nil {
			t.Fatalf("ExtractStill: %v", err)
		}
		if ct != "image/jpeg" || string(data) != "\xff\xd8fake-jpeg\xff\xd9" {
			t.Fatalf("got (%q, %q), want image/jpeg", ct, string(data))
		}
		if len(gotArgs) != 1 {
			t.Fatalf("expected 1 ffmpeg invocation, got %d", len(gotArgs))
		}
		args := gotArgs[0]
		if !hasArgPair(args, "-ss", secs(127708*time.Millisecond)) {
			t.Fatalf("expected -ss at start+1.5s, args=%v", args)
		}
		if !hasArgPair(args, "-frames:v", "1") || !hasArgPair(args, "-vcodec", "mjpeg") {
			t.Fatalf("missing still output flags: %v", args)
		}
		vf := argValue(args, "-vf")
		if !strings.Contains(vf, "scale=1280:720") || !strings.Contains(vf, "tonemapx=") || !strings.HasSuffix(vf, "format=yuvj420p") {
			t.Fatalf("unexpected HDR still filter chain: %q", vf)
		}
	})

	t.Run("falls back to exact start when offset probe produces empty output", func(t *testing.T) {
		r := newFakeRunner()
		var seeks []string
		r.runFunc = func(_ context.Context, cmd Command) error {
			seeks = append(seeks, argValue(cmd.Args, "-ss"))
			if len(seeks) == 1 {
				return nil // empty output on first attempt
			}
			_, err := cmd.Stdout.Write([]byte("\xff\xd8fallback-jpeg\xff\xd9"))
			return err
		}
		m := (&Manager{runner: r}).setTestState(hardwareState{
			ffmpeg: "ffmpeg",
			feat: features{
				filters: map[string]bool{"zscale": true, "tonemap": true},
			},
		})

		ct, data, err := m.ExtractStill(t.Context(), "http://127.0.0.1:12345/menu.m2ts", hdrInfo, 10*time.Second, 3840, 2160)
		if err != nil {
			t.Fatalf("ExtractStill: %v", err)
		}
		if ct != "image/jpeg" || string(data) != "\xff\xd8fallback-jpeg\xff\xd9" {
			t.Fatalf("got (%q, %q)", ct, string(data))
		}
		if len(seeks) != 2 || seeks[0] != secs(11500*time.Millisecond) || seeks[1] != secs(10*time.Second) {
			t.Fatalf("unexpected seek sequence: %v", seeks)
		}
		// Still output is always capped to at most 1920x1080 even when caller asks for 4K.
		w, h := stillTargetSize(hdrInfo.Video(), 3840, 2160)
		if w != 1920 || h != 1080 {
			t.Fatalf("stillTargetSize(4K, 3840, 2160) = %dx%d, want 1920x1080", w, h)
		}
	})

	t.Run("rejects sources without video", func(t *testing.T) {
		m := (&Manager{runner: newFakeRunner()}).setTestState(hardwareState{ffmpeg: "ffmpeg"})
		audioOnly := core.MediaInfo{Streams: []core.StreamInfo{{Index: 0, Type: "audio", Codec: "aac"}}}
		if _, _, err := m.ExtractStill(t.Context(), "http://127.0.0.1:12345/audio.m2ts", audioOnly, 0, 1280, 720); err == nil {
			t.Fatal("expected error for audio-only media info")
		}
	})
}

func hasArgPair(args []string, key, val string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == key && args[i+1] == val {
			return true
		}
	}
	return false
}
