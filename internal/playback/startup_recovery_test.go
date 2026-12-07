package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type startupStallEngine struct {
	core.Engine
	entered chan struct{}
	resume  chan struct{}
}

func (e *startupStallEngine) Open(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	src, err := e.Engine.Open(ctx, id, nzb)
	if err != nil || id != "primary" {
		return src, err
	}
	return &startupStallSource{MediaSource: src, engine: e}, nil
}

type startupStallSource struct {
	core.MediaSource
	engine *startupStallEngine
}

func (s *startupStallSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if !core.IsPlaybackProbe(ctx) && core.SourceReadOrigin(ctx).Component == "playback.loopback" {
		select {
		case s.engine.entered <- struct{}{}:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		select {
		case <-s.engine.resume:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return s.ReadAt(p, off)
}

type startupOutput struct {
	*fakeHLS
	ready atomic.Bool
}

func (h *startupOutput) SwapWouldCopyVideo(core.MediaInfo) bool { return false }

func (h *startupOutput) RecoveryBuffer() core.RecoveryBuffer {
	if h.ready.Load() {
		return core.RecoveryBuffer{ReadyUntil: time.Second}
	}
	return core.RecoveryBuffer{}
}

func (h *startupOutput) SwapInput(ctx context.Context, input string, info core.MediaInfo, at time.Duration) error {
	if v := info.Video(); v == nil || v.Codec != "hevc" {
		return errors.New("expected replacement that needs video encoding")
	}
	if err := readStartupRange(ctx, input); err != nil {
		return err
	}
	h.ready.Store(true)
	return h.fakeHLS.SwapInput(ctx, input, info, at)
}

func (h *startupOutput) WaitForReplacementOutput(context.Context, string) error {
	if !h.ready.Load() {
		return errors.New("no playable replacement output")
	}
	return nil
}

func readStartupRange(ctx context.Context, input string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, input, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", "bytes=0-4095")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	n, err := io.Copy(io.Discard, resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusPartialContent || n != 4096 {
		return fmt.Errorf("loopback read returned %d and %d bytes", resp.StatusCode, n)
	}
	return nil
}

func TestPreFrameStarvation(t *testing.T) {
	for _, scenario := range []string{"encoded replacement", "brief stall", "no viable replacement"} {
		t.Run(scenario, func(t *testing.T) {
			primary := mkv("primary", 64<<20, time.Minute)
			next := mkv("next", 12<<20, time.Minute)
			next.Codec = "hevc"
			if scenario == "no viable replacement" {
				next.Size = primary.Size
			}
			var e *startupStallEngine
			var lookup *synchronizedHLSLookup
			h := newHarness(t, []*fakeRelease{primary, next}, []string{primary.ID, next.ID}, func(h *harness, o *Options) {
				o.SpeedCheckInterval = time.Hour
				e = &startupStallEngine{Engine: h.engine, entered: make(chan struct{}), resume: make(chan struct{})}
				h.testEngine = e
				lookup = &synchronizedHLSLookup{Transcoder: h.tr}
				h.testTranscode = lookup
			})
			ps := h.prepare(owner, movieKey, "startup-stall")
			s := h.m.lookup(ps.ID)
			g := s.current()
			out := &startupOutput{fakeHLS: h.tr.addHLS(ps.ID)}
			lookup.set(out)
			h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionTranscode})
			if scenario == "encoded replacement" {
				// Speculative preparation prefers copies. A converting
				// candidate must still be available for hard recovery.
				h.m.prepareSpeedAlternate(g)
				g.standby.mu.Lock()
				prepared := g.standby.prepared
				g.standby.mu.Unlock()
				<-prepared
			}

			events := make(chan Event, 12)
			unsubscribe := h.m.Subscribe(func(ev Event) {
				if ev.Kind == "downfailover" || ev.Kind == "error" || ev.Kind == "stop" {
					events <- ev
				}
			})
			defer unsubscribe()
			start := h.clock.Now()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- readStartupRange(ctx, h.m.urlFor(g)) }()
			<-e.entered
			h.clock.Advance(startupStallEvidence)
			h.m.checkSpeeds()
			if s.current() != g || h.m.lookup(ps.ID) == nil {
				t.Fatal("startup switched during the grace window")
			}
			if scenario == "brief stall" {
				close(e.resume)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				out.ready.Store(true) // first complete segment from the primary
				h.clock.Advance(startupStallDeadline)
				h.m.checkSpeeds()
				if s.current() != g || h.m.lookup(ps.ID) == nil {
					t.Fatal("recovered startup switched source")
				}
				return
			}

			// An encoder restart replaces the blocked HTTP read. Its new
			// read must inherit the original startup deadline.
			cancel()
			<-done
			restartCtx, cancelRestart := context.WithCancel(t.Context())
			restarted := make(chan error, 1)
			go func() { restarted <- readStartupRange(restartCtx, h.m.urlFor(g)) }()
			defer func() {
				cancelRestart()
				<-restarted
			}()
			<-e.entered
			h.clock.Advance(startupStallDeadline - startupStallEvidence)
			h.m.checkSpeeds()
			if scenario == "encoded replacement" {
				if ev := <-events; ev.Kind != "downfailover" || !ev.At.Equal(start.Add(startupStallDeadline)) {
					t.Fatalf("handoff event = %+v", ev)
				}
				if s.current().releaseID() != next.ID || !out.ready.Load() {
					t.Fatal("replacement did not produce playable output")
				}
				return
			}
			var terminal Event
			for ev := <-events; ev.Kind != "stop"; ev = <-events {
				if ev.Error == errStartupSourceUnavailable.Error() {
					terminal = ev
				}
			}
			if h.m.lookup(ps.ID) != nil || !terminal.At.Equal(start.Add(startupStallDeadline)) {
				t.Fatalf("startup did not end at the deadline: %+v", terminal)
			}
			opens := h.engine.openCount()
			h.clock.Advance(5 * startupStallDeadline)
			h.m.checkSpeeds()
			if h.engine.openCount() != opens {
				t.Fatal("terminal startup re-entered candidate selection")
			}
		})
	}
}

func TestDownFailoverMeasuredZeroIsNotAnUnmeasuredBudget(t *testing.T) {
	primary := mkv("primary", 64<<20, time.Minute)
	next := mkv("next", 12<<20, time.Minute)
	h := newHarness(t, []*fakeRelease{primary, next}, []string{primary.ID, next.ID})
	ps := h.prepare(owner, movieKey, "measured-zero")
	s := h.m.lookup(ps.ID)
	g := s.current()
	h.tr.addHLS(ps.ID)
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionTranscode})
	_, err := h.m.failoverWith(t.Context(), s, g, 0, failoverOpts{down: true, sourceMeasured: true})
	if !errors.Is(err, core.ErrNotAvailable) || s.current() != g {
		t.Fatalf("measured zero admitted a candidate: current=%v err=%v", s.current().releaseID(), err)
	}
}

func TestPreFrameStarvationProducesDecodableHandoff(t *testing.T) {
	if testing.Short() {
		t.Skip("requires FFmpeg")
	}
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	fp, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	dir := t.TempDir()
	fixture := filepath.Join(dir, "replacement.mkv")
	args := []string{"-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24",
		"-t", "6", "-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "pools=1:frame-threads=1", fixture}
	if out, err := mediaproc.CommandContext(ctx, time.Minute, ff, args...).CombinedOutput(); err != nil {
		t.Fatalf("encode fixture: %v: %s", err, out)
	}
	data, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	probed, err := transcode.ProbeSource(ctx, bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	tc, err := transcode.New(config.Transcode{
		FFmpegPath: ff, FFprobePath: fp, HWAccel: "none", TempDir: filepath.Join(dir, "hls"),
	}, slog.Default(), transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tc.Close() })
	next := mkv("next", int64(len(data)), probed.Duration)
	next.Content, next.Codec = data, "hevc"
	primary := mkv("primary", next.Size*2, next.Duration)
	var engine *startupStallEngine
	h := newHarness(t, []*fakeRelease{primary, next}, []string{primary.ID, next.ID}, func(h *harness, o *Options) {
		o.SpeedCheckInterval = time.Hour
		engine = &startupStallEngine{Engine: h.engine, entered: make(chan struct{}), resume: make(chan struct{})}
		h.testEngine, h.testTranscode = engine, tc
		h.nativeProbe = func(_ context.Context, src core.MediaSource) (*core.MediaInfo, error) {
			info := core.CloneMediaInfo(*probed)
			info.Size = src.Size()
			if src.Name() == primary.Name {
				info.Streams[0].Codec = "h264"
			}
			return &info, nil
		}
	})
	ps := h.prepare(owner, movieKey, "startup-real-output")
	events := make(chan Event, 4)
	unsubscribe := h.m.Subscribe(func(ev Event) {
		if ev.Kind == "downfailover" || ev.Kind == "error" {
			events <- ev
		}
	})
	defer unsubscribe()
	caps := defaultCaps("startup-real-output")
	caps.HLSContainers = []string{"mpegts"}
	decision := tc.Decide(ps.Info, caps, core.DecideOptions{DirectStream: true, AudioStream: -1, SubtitleStream: -1})
	h.m.SetDecision(ps.ID, decision)
	hs, err := tc.StartHLS(ctx, core.HLSRequest{
		SessionID: ps.ID, InputURL: h.m.InputURL(ps.ID), Info: ps.Info, Decision: decision, SegmentDuration: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-engine.entered:
	case <-ctx.Done():
		t.Fatal("encoder never requested the primary:", ctx.Err())
	}
	start := h.clock.Now()
	h.clock.Advance(startupStallDeadline)
	h.m.checkSpeeds()
	select {
	case ev := <-events:
		if ev.Kind != "downfailover" || !ev.At.Equal(start.Add(startupStallDeadline)) {
			t.Fatalf("handoff event = %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("no startup handoff:", ctx.Err())
	}

	playlist := httptest.NewRecorder()
	hs.ServePlaylist(playlist, httptest.NewRequest(http.MethodGet, "/index.m3u8", nil).WithContext(ctx))
	var name string
	for _, line := range strings.Split(playlist.Body.String(), "\n") {
		if n, ok := transcode.ParseSegmentName(line); ok && n == 0 {
			name = line
			break
		}
	}
	if name == "" {
		t.Fatalf("missing opening segment in %q", playlist.Body.String())
	}
	w := httptest.NewRecorder()
	hs.ServeSegment(w, httptest.NewRequest(http.MethodGet, "/"+name, nil).WithContext(ctx), 0)
	if w.Code != http.StatusOK || w.Body.Len() == 0 {
		t.Fatalf("opening segment: status %d, %d bytes", w.Code, w.Body.Len())
	}
	// Decode the first picture and require H.264, proving the HEVC
	// replacement passed through the promised encoder contract.
	cmd := mediaproc.CommandContext(ctx, time.Minute, ff, "-hide_banner", "-loglevel", "error", "-c:v", "h264",
		"-i", "pipe:0", "-frames:v", "1", "-f", "framehash", "pipe:1")
	cmd.Stdin = w.Body
	if frame, err := cmd.CombinedOutput(); err != nil || !bytes.Contains(frame, []byte("\n0,")) {
		t.Fatalf("decode first picture: %v: %s", err, frame)
	}
}
