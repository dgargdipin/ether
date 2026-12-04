package stream

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
)

func TestGlassToGlassKeyLatencyHD(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)

	for _, res := range []struct {
		name string
		w, h int
	}{
		{name: "720p", w: 1280, h: 720},
		{name: "1080p", w: 1920, h: 1080},
	} {
		t.Run(res.name, func(t *testing.T) {
			ctx := t.Context()
			published := make(chan struct{}, 1)
			logger := slog.New(slog.NewTextHandler(fragmentPublicationWriter{published}, &slog.HandlerOptions{Level: slog.LevelDebug}))

			factory := EngineFactory(func() Sidecar {
				return NewFakeSidecar(FakeSidecarConfig{
					Width:        res.w,
					Height:       res.h,
					MenuPlaylist: -1,
					MainPlaylist: 800,
				})
			},
				WithFFmpegPath(ffmpeg),
				WithFPS(24),
				WithPartDuration(250*time.Millisecond),
				WithPartsPerSegment(2),
			)
			eng := factory().(*Engine)
			defer eng.Close()

			_, err := eng.Start(ctx, disc.Disc{
				Format: disc.BDJ,
				Request: disc.DiscSessionRequest{
					TitleID:  "bdj-lat-" + res.name,
					Start:    "topMenu",
					Viewport: disc.Viewport{Width: res.w, Height: res.h},
					Pointer:  true,
				},
				Context: ctx,
				Logger:  logger,
			})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}

			sess := eng.Session()
			if err := sess.WaitStreamReady(ctx); err != nil {
				t.Fatalf("WaitStreamReady: %v", err)
			}

			keys := []disc.DiscKey{"down", "down", "up", "up", "down"}
			for _, k := range keys {
				before := sess.Metrics().Samples
				if _, err := eng.Input(ctx, disc.DiscInput{Action: "key", Key: k}); err != nil {
					t.Fatalf("Input %s: %v", k, err)
				}
				select {
				case <-published:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if got := sess.Metrics().Samples; got != before+1 {
					t.Fatalf("key %s recorded %d new samples, want 1", k, got-before)
				}
			}

			m := sess.Metrics()
			t.Logf("%s (%dx%d @ 24fps, 250ms LL-HLS parts): samples=%d last=%v (input->overlay=%v, overlay->seg=%v) p50=%v p95=%v",
				res.name, res.w, res.h, m.Samples, m.LastGlassToGlass, m.LastInputToOverlay, m.LastOverlayToSegment, m.P50GlassToGlass, m.P95GlassToGlass)
			if m.LastGlassToGlass != m.LastInputToOverlay+m.LastOverlayToSegment {
				t.Fatalf("latency stages do not add up: %+v", m)
			}
		})
	}
}

type fragmentPublicationWriter struct {
	published chan<- struct{}
}

func (w fragmentPublicationWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "BD-J menu input fragment published") {
		w.published <- struct{}{}
	}
	return len(p), nil
}
