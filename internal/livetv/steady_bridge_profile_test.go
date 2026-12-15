package livetv

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// Profile the real Steady playout loop against a local 1280x720, 60000/1001
// H.264/AAC transport stream. Use -cpuprofile and -memprofile with this test.
func TestSteadyFrameBridgeProfile(t *testing.T) {
	input := os.Getenv("ETHER_STEADY_PROFILE_TS")
	if input == "" {
		t.Skip("set ETHER_STEADY_PROFILE_TS to a local 720p59.94 H.264 TS fixture")
	}
	manager, _ := steadyBridgeTestManager(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	format := transcode.RawFormat{Width: 1280, Height: 720, FPSNum: 60000, FPSDen: 1001, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	plan := broadcastPlan{id: "profile", programme: true, open: func(ctx context.Context) (transcode.Decoder, func(), error) {
		d, err := manager.StartDecoder(ctx, transcode.DecoderRequest{InputURL: input, Format: format, Live: true, PoolVideo: true, InputFormat: "mpegts"})
		return d, nil, err
	}}
	b, err := newBroadcast(ctx, manager, &broadcastFakePlanner{plan: plan}, format)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	b.burstNoWait = true
	index, err := b.addRendition(ctx, "main", core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", AudioCodec: "aac", MaxHeight: 720, BitrateKbps: 5000})
	if err != nil {
		t.Fatal(err)
	}
	b.start()
	for seq := int64(-1); seq < 11; {
		segment, err := index.Wait(ctx, seq)
		if err != nil {
			t.Fatal(err)
		}
		seq = segment.Seq
	}
}

func steadyBridgeTestManager(t *testing.T) (*transcode.Manager, string) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	manager, err := transcode.New(config.Transcode{FFmpegPath: ffmpeg, FFprobePath: ffprobe, TempDir: filepath.Join(t.TempDir(), "outputs")}, slog.New(slog.NewTextHandler(io.Discard, nil)), transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	return manager, ffmpeg
}

func TestSteadyPooledPictureAcrossRepeatAndRenditions(t *testing.T) {
	manager, ffmpeg := steadyBridgeTestManager(t)
	ctx := t.Context()
	input := filepath.Join(t.TempDir(), "input.ts")
	args := []string{"-v", "error", "-f", "lavfi", "-i", "testsrc2=size=64x64:rate=30", "-f", "lavfi", "-i", "sine=sample_rate=48000", "-t", "2", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-f", "mpegts", input}
	if out, err := mediaproc.CommandContext(ctx, time.Minute, ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	format := transcode.RawFormat{Width: 64, Height: 64, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	d, err := manager.StartDecoder(ctx, transcode.DecoderRequest{InputURL: input, Format: format, PoolVideo: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	next := func() transcode.RawFrame {
		t.Helper()
		f, err := d.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	first := next()
	want := bytes.Clone(first.Video)
	a, b := newBroadcastFrameQueue(1), newBroadcastFrameQueue(1)
	defer a.close()
	defer b.close()
	a.push(first, false, false)
	b.push(first, false, false)
	first.ReleaseVideo()

	second := next()
	_, repeating, _ := b.push(second, false, false)
	b.push(second, true, false) // The queued repeat now owns its old picture independently.
	second.ReleaseVideo()
	if !repeating {
		t.Fatal("expected the backlogged rendition to repeat its held picture")
	}

	// Keep the second rendition's repeat queued while the first rendition
	// reads its original and the decoder cycles through more pictures.
	started, advanced, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	held, ok := a.pop(ctx)
	if !ok {
		t.Fatal("missing initial picture")
	}
	a.close()
	original, ok := b.pop(ctx)
	if !ok {
		t.Fatal("missing original picture")
	}
	original.ReleaseVideo()
	go func() {
		defer close(done)
		defer held.ReleaseVideo()
		close(started)
		<-advanced
		if !bytes.Equal(held.Video, want) {
			t.Error("first rendition's picture was overwritten")
		}
	}()
	finishRead := sync.OnceFunc(func() { close(advanced); <-done })
	defer finishRead()
	<-started
	for range 20 {
		f := next()
		f.ReleaseVideo()
	}
	finishRead()
	for range 20 {
		f := next()
		f.ReleaseVideo()
	}
	repeat, ok := b.pop(ctx)
	if !ok {
		t.Fatal("missing repeated picture")
	}
	defer repeat.ReleaseVideo()
	if !repeat.RepeatVideo || !bytes.Equal(repeat.Video, want) {
		t.Fatal("second rendition's repeat did not preserve the held picture")
	}
}
