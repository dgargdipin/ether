package livetv

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type remoteSampleEncoder struct{ broadcastFakeEncoder }

func (e *remoteSampleEncoder) Write(ctx context.Context, f transcode.RawFrame) error {
	n := len(f.Video) * 2 / 3
	return e.broadcastFakeEncoder.Write(ctx, transcode.RawFrame{Video: []byte{f.Video[0], f.Video[1], f.Video[2], f.Video[3], f.Video[n], f.Video[n+n/4]}, PCM: f.PCM})
}

type slowRemoteBroadcastRunner struct {
	*transcode.Manager
	encoder  *remoteSampleEncoder
	attempts atomic.Int64
	offset   atomic.Int64
	origin   time.Time
}

func (r *slowRemoteBroadcastRunner) StartEncoder(context.Context, transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
	return r.encoder, nil
}
func (r *slowRemoteBroadcastRunner) StartDecoder(ctx context.Context, req transcode.DecoderRequest) (transcode.Decoder, error) {
	r.offset.Store(int64(req.Offset))
	if r.attempts.Add(1) == 1 {
		return &frameGateDecoder{broadcastFakeDecoder: &broadcastFakeDecoder{format: req.Format, closed: make(chan struct{})}, limit: 30}, nil
	}
	return r.Manager.StartDecoder(ctx, req)
}

// Seek into a range-served MKV at >1h40. Hold the first remote response until
// the replacement has spent 48 broadcast ticks on standby. The first decoder
// stalls so the replacement must get its own startup grace.
func TestBroadcastSlowStartLargeOffsetRemote(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("real ffmpeg slow remote seek")
	}
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	fp, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip(err)
	}
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "long.mkv")
	// The large offset depends on the container timeline. Keep the entire
	// duration and AAC track with a smaller silent source.
	if out, e := mediaproc.CommandContext(ctx, 2*time.Minute, ff, "-v", "error", "-y", "-f", "lavfi", "-i", "color=red:size=64x36:rate=1", "-f", "lavfi", "-i", "anullsrc=r=8000:cl=stereo", "-t", "6104", "-c:v", "libx264", "-threads", "1", "-preset", "ultrafast", "-tune", "zerolatency", "-g", "10", "-c:a", "aac", "-b:a", "16k", path).CombinedOutput(); e != nil {
		t.Fatalf("fixture:%v %s", e, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var ranges atomic.Int64
	requested := make(chan struct{})
	responseReady := make(chan struct{})
	noteRequest := sync.OnceFunc(func() { close(requested) })
	release := sync.OnceFunc(func() { close(responseReady) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Range"), "bytes=") {
			ranges.Add(1)
		}
		noteRequest()
		select {
		case <-r.Context().Done():
			return
		case <-responseReady:
		}
		http.ServeContent(w, r, filepath.Base(path), time.Time{}, bytes.NewReader(data))
	}))
	defer server.Close()
	defer release()
	manager, err := transcode.New(config.Transcode{FFmpegPath: ff, FFprobePath: fp, TempDir: filepath.Join(dir, "out")}, slog.New(slog.NewTextHandler(io.Discard, nil)), transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	runner := &slowRemoteBroadcastRunner{Manager: manager, encoder: &remoteSampleEncoder{broadcastFakeEncoder: broadcastFakeEncoder{updated: make(chan struct{}, 1)}}, origin: time.Now()}
	s := testService(t, Options{Playback: &lookDemoPlayback{path: server.URL + "/long.mkv"}, StyleScreens: func(string) *config.LiveTVScreens { return &config.LiveTVScreens{NoSignal: "static", ApplyTo: "all"} }})
	format := transcode.RawFormat{Width: 64, Height: 36, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	origin := time.Now()
	c := testChannel()
	c.Look = &ChannelLook{LookID: "signal-test"}
	c.Mode = "order"
	c.Items = []Item{{Key: 1, Title: "Slow remote programme", DurationMS: 24 * 60 * 60 * 1000}}
	c.Epoch = origin.Add(-6000 * time.Second)
	// Mode=order uses the weekly midnight anchor. Use the legacy epoch recipe so
	// the requested join is exactly the large offset under test.
	c.Mode = ""
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	s.ReconcileEnabled()
	planner := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: format, runner: runner}
	b, err := newBroadcast(ctx, runner, planner, format)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	if _, err = b.addRendition(ctx, "main", core.Decision{}); err != nil {
		t.Fatal(err)
	}
	runner.origin = time.Now()
	b.origin = runner.origin
	b.start()
	select {
	case <-requested:
	case <-ctx.Done():
		t.Fatalf("replacement did not request the remote input: %v", ctx.Err())
	}
	// Count only frames after the first HTTP request has reached the fixture.
	start := len(runner.encoder.snapshot())
	framesWhileWaiting := 0
	if err := runner.encoder.waitForFrames(ctx, start, func(transcode.RawFrame) bool {
		framesWhileWaiting++
		return framesWhileWaiting == 48
	}); err != nil {
		t.Fatalf("standby stopped while the range response was held: %v", err)
	}
	release()
	red := 0
	if err := runner.encoder.waitForFrames(ctx, start+framesWhileWaiting, func(frame transcode.RawFrame) bool {
		if len(frame.Video) == 6 && frame.Video[0] >= 79 && frame.Video[0] <= 83 && frame.Video[4] >= 88 && frame.Video[4] <= 92 && frame.Video[5] >= 238 {
			red++
		}
		return red >= 30
	}); err != nil {
		t.Fatalf("remote never played: %v attempts=%d offset=%s frames=%s", err, runner.attempts.Load(), time.Duration(runner.offset.Load()), strconv.Itoa(len(runner.encoder.snapshot())))
	}
	b.close()
	if runner.offset.Load() < int64(6000*time.Second) {
		t.Fatal("large seek lost", time.Duration(runner.offset.Load()))
	}
	if runner.attempts.Load() != 2 {
		t.Fatalf("slow decoder repeatedly abandoned: %d", runner.attempts.Load())
	}
	if ranges.Load() < 1 {
		t.Fatal("fixture was not range-seeked")
	}
	t.Logf("remote recovered after %s, offset=%s, range requests=%d", time.Since(runner.origin), time.Duration(runner.offset.Load()), ranges.Load())
}
