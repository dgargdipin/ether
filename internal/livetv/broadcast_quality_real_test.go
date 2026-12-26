package livetv

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// countingRunner counts real encoders from start to exit.
type countingRunner struct {
	*transcode.Manager
	mu         sync.Mutex
	live, peak int
}

type countedEncoder struct {
	transcode.ContinuousEncoder
	runner *countingRunner
	once   sync.Once
}

func (r *countingRunner) StartEncoder(ctx context.Context, req transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
	e, err := r.Manager.StartEncoder(ctx, req)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.live++
	r.peak = max(r.peak, r.live)
	r.mu.Unlock()
	return &countedEncoder{ContinuousEncoder: e, runner: r}, nil
}
func (e *countedEncoder) Close() error {
	err := e.ContinuousEncoder.Close()
	e.once.Do(func() { e.runner.mu.Lock(); e.runner.live--; e.runner.mu.Unlock() })
	return err
}
func (e *countedEncoder) Retune(to, from transcode.RetuneStep) <-chan transcode.RetuneResult {
	return e.ContinuousEncoder.(retuner).Retune(to, from)
}

// One real encoder slot serves a full and a limited viewer: FFmpeg lowers
// its bitrate in place, the limited viewer gets only media within their limit, and
// the picture goes back up when they leave.
func TestOneRealEncoderServesBothViewers(t *testing.T) {
	if testing.Short() {
		t.Skip("real ffmpeg")
	}
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg absent")
	}
	fp, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe absent")
	}
	manager, err := transcode.New(config.Transcode{FFmpegPath: ff, FFprobePath: fp, TempDir: t.TempDir(), MaxTranscodes: 1}, slog.New(slog.DiscardHandler), transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	h := newStagedChannel(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	format := transcode.RawFormat{Width: 640, Height: 360, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	runner := &countingRunner{Manager: manager}
	plan := broadcastPlan{id: "programme", policy: h.tag, open: func(context.Context) (transcode.Decoder, func(), error) {
		return &broadcastFakeDecoder{format: format, closed: make(chan struct{})}, nil, nil
	}}
	b, err := newBroadcast(ctx, runner, broadcastFakePlanner{plan: plan, screenPlan: plan}, format)
	if err != nil {
		t.Fatal(err)
	}
	b.segment = time.Second
	b.ladder = pictureLadder{full: pictureStep{height: 360, kbps: 6000}, busy: pictureStep{height: 360, kbps: 3750, faster: true}, shareFrom: 3000, smaller: []pictureStep{{height: 180, kbps: 2000}}}
	reg := broadcastRegistry{}
	defer reg.close()
	tune := func(id string, step pictureStep, kbps int) *session {
		t.Helper()
		caps := fmp4Caps
		caps.MaxBitrateKbps = kbps
		lease, err := reg.acquire(ctx, broadcastKey{channelID: h.c.ID}, id, core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", AudioCodec: "aac", MaxHeight: step.height, BitrateKbps: step.kbps, AudioChannels: 2, AudioSampleRate: 48000}, func() (*broadcast, error) { return b, nil }, caps)
		if err != nil {
			t.Fatalf("%s was refused: %v", id, err)
		}
		if err := lease.awaitLimit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := lease.broadcast.renditions[lease.rendition].encoder.Segments().Wait(ctx, -1); err != nil {
			t.Fatal(err)
		}
		return &session{ctx: ctx, user: core.User{ID: 1, IsOwner: true}, ready: true, caps: caps, info: SessionInfo{ID: id, UserID: 1, Channel: h.c}, broadcast: lease}
	}
	playlist := func(ss *session) string {
		_, body := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastPlaylist(w, r, ss) })
		return body
	}
	runs := func(ss *session) (out []pictureStep) {
		playlist(ss)
		ss.delivery.mu.Lock()
		defer ss.delivery.mu.Unlock()
		for _, span := range ss.delivery.spans {
			_, _, height, bandwidth := span.format()
			out = append(out, pictureStep{height: height, kbps: bandwidth / 1000})
		}
		return out
	}
	waitFor := func(ss *session, n int) []pictureStep {
		t.Helper()
		for {
			if got := runs(ss); len(got) >= n {
				return got
			}
			select {
			case <-ctx.Done():
				t.Fatalf("still %+v:\n%s", runs(ss), playlist(ss))
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	full := tune("full", b.ladder.full, 0)
	waitFor(full, 1)
	limited := tune("full", b.ladder.full, 3000)
	waitFor(limited, 1)
	first := limited.delivery.window(time.Time{}, deliveryEnd)[0]
	if rate := float64(first.Bytes) * 8 / 1000 / first.Duration.Seconds(); first.Bytes == 0 || rate > 3000 {
		t.Fatalf("the limited viewer starts on %.0f kbps", rate)
	}
	if got := waitFor(limited, 2); got[len(got)-1] != (pictureStep{height: 360, kbps: 3000}) {
		t.Fatalf("the limited viewer was sent %+v", got)
	}
	waitFor(full, 2)
	body := playlist(full)
	if !strings.Contains(body, "#EXT-X-DISCONTINUITY\n#EXT-X-MAP") {
		t.Fatalf("the change is not marked:\n%s", body)
	}
	limited.broadcast.close()
	if got := waitFor(full, 3); got[0].kbps != 6000 || got[1].kbps != 3000 || got[2].kbps != 6000 || got[1].height != 360 || got[2].height != 360 {
		t.Fatalf("the full viewer was sent %+v", got)
	}
	// Every listed segment is served, from whichever run made it.
	body = playlist(full)
	for _, part := range strings.Split(body, "relay/")[1:] {
		name, _, _ := strings.Cut(part, "?")
		name, _, _ = strings.Cut(name, "\n")
		w := httptest.NewRecorder()
		var number int64
		for _, c := range strings.TrimSuffix(name, ".m4s") {
			number = number*10 + int64(c-'0')
		}
		h.s.serveBroadcastFMP4(w, httptest.NewRequest(http.MethodGet, "/", nil), full, number)
		if w.Code != http.StatusOK || w.Body.Len() == 0 {
			t.Fatalf("segment %s: %d", name, w.Code)
		}
	}
	runner.mu.Lock()
	peak := runner.peak
	runner.mu.Unlock()
	if peak != 1 {
		t.Fatalf("%d encoders ran for one slot", peak)
	}
	full.broadcast.close()
	full.delivery.close()
}
