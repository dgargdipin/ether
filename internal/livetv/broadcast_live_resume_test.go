package livetv

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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

type liveResumeRunner struct {
	*transcode.Manager
	encoder *broadcastFakeEncoder
}

func (r liveResumeRunner) StartEncoder(context.Context, transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
	return r.encoder, nil
}

type frameNotifyingDecoder struct {
	transcode.Decoder
	onFrame func()
}

func (d frameNotifyingDecoder) Next(ctx context.Context) (transcode.RawFrame, error) {
	frame, err := d.Decoder.Next(ctx)
	if err == nil {
		d.onFrame()
	}
	return frame, err
}

// A provider may keep serving its last eight segments throughout an outage.
// Reopening that playlist must not replay old source PTS. The screen remains
// until the same live playlist publishes genuinely new media.
func TestBroadcastStaleLivePlaylistDoesNotReplay(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("real ffmpeg stale live HLS")
	}
	ff, e := exec.LookPath("ffmpeg")
	if e != nil {
		t.Skip(e)
	}
	fp, e := exec.LookPath("ffprobe")
	if e != nil {
		t.Skip(e)
	}
	ctx := t.Context()
	dir := t.TempDir()
	if out, e := mediaproc.CommandContext(ctx, 2*time.Minute, ff, "-v", "error", "-y", "-f", "lavfi", "-i", "color=red:size=64x36:rate=30", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "40", "-c:v", "libx264", "-threads", "1", "-preset", "ultrafast", "-g", "120", "-sc_threshold", "0", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2", "-f", "hls", "-hls_time", "4", "-hls_list_size", "0", "-hls_segment_filename", filepath.Join(dir, "seg-%03d.ts"), filepath.Join(dir, "full.m3u8")).CombinedOutput(); e != nil {
		t.Fatalf("fixture:%v %s", e, out)
	}
	segments := make(map[string][]byte)
	for n := range 10 {
		name := fmt.Sprintf("seg-%03d.ts", n)
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		segments["/"+name] = data
	}
	var advancing atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			first := 0
			if advancing.Load() {
				first = 2
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:%d\n", first)
			for n := first; n < first+8; n++ {
				fmt.Fprintf(w, "#EXTINF:4.000000,\nseg-%03d.ts\n", n)
			}
			return
		}
		data, ok := segments[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(data))
	}))
	defer server.Close()
	manager, e := transcode.New(config.Transcode{FFmpegPath: ff, FFprobePath: fp, TempDir: filepath.Join(dir, "out")}, slog.New(slog.NewTextHandler(io.Discard, nil)), transcode.WithoutHWDetection())
	if e != nil {
		t.Fatal(e)
	}
	defer manager.Close()
	encoder := &broadcastFakeEncoder{updated: make(chan struct{}, 1)}
	runner := liveResumeRunner{manager, encoder}
	s := testService(t, Options{})
	watermark := &providerBroadcastPlanner{}
	format := smallBroadcastFormat()
	var attempts atomic.Int64
	staleDecoded := make(chan struct{})
	noteStaleFrame := sync.OnceFunc(func() { close(staleDecoded) })
	plan := broadcastPlan{id: "live-provider", open: func(ctx context.Context) (transcode.Decoder, func(), error) {
		attempt := attempts.Add(1)
		d, e := runner.StartDecoder(ctx, transcode.DecoderRequest{InputURL: server.URL + "/index.m3u8", Format: format, Live: true})
		if e != nil {
			return nil, nil, e
		}
		if attempt > 1 {
			d = frameNotifyingDecoder{Decoder: d, onFrame: noteStaleFrame}
		}
		return &providerBroadcastDecoder{decoder: d, planner: watermark, sourceID: "provider", ready: func() {}}, nil, nil
	}}
	b, e := newBroadcast(ctx, runner, broadcastFakePlanner{plan: plan, screenPlan: s.signalPlan(Channel{ID: "live", Screens: &ChannelScreens{NoSignal: "static"}}, "reconnecting", "", format)}, format)
	if e != nil {
		t.Fatal(e)
	}
	defer b.close()
	if _, e = b.addRendition(ctx, "main", core.Decision{}); e != nil {
		t.Fatal(e)
	}
	b.start()
	last := time.Duration(-1)
	screen := 0
	err := encoder.waitForFrames(ctx, 0, func(frame transcode.RawFrame) bool {
		if frame.SourcePTSValid {
			if frame.SourcePTS < last {
				return true
			}
			last = frame.SourcePTS
			screen = 0
		} else if last >= time.Second {
			screen++
		}
		return screen >= 60 && attempts.Load() >= 2
	})
	if err != nil {
		t.Fatalf("stale playlist did not hold screen: last=%s screenTicks=%d attempts=%d: %v", last, screen, attempts.Load(), err)
	}
	if screen < 60 || attempts.Load() < 2 {
		t.Fatal("replayed source PTS before the playlist advanced")
	}
	select {
	case <-staleDecoded:
	case <-ctx.Done():
		t.Fatalf("replacement never decoded the stale playlist: %v", ctx.Err())
	}
	advancing.Store(true)
	if err := encoder.waitForFrames(ctx, 0, func(frame transcode.RawFrame) bool {
		return frame.SourcePTSValid && frame.SourcePTS > last+time.Second
	}); err != nil {
		t.Fatalf("new media never resumed: %v", err)
	}
	b.close()
	last = -1
	for i, frame := range encoder.snapshot() {
		if frame.SourcePTSValid {
			if frame.SourcePTS < last {
				t.Fatalf("source PTS went backwards at tick%d: %s after%s", i, frame.SourcePTS, last)
			}
			last = frame.SourcePTS
		}
	}
	t.Logf("continuous live output resumed only on new PTS, attempts=%d finalPTS=%s", attempts.Load(), last)
}
