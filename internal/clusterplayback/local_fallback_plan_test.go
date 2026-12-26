package clusterplayback

import (
	"context"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type planStubProcess struct {
	done chan struct{}
	once sync.Once
}

func newPlanStubProcess() *planStubProcess {
	return &planStubProcess{done: make(chan struct{})}
}

func (p *planStubProcess) Done() <-chan struct{} { return p.done }
func (p *planStubProcess) Err() error            { return nil }
func (p *planStubProcess) Stop()                 { p.once.Do(func() { close(p.done) }) }
func (p *planStubProcess) Pause() error          { return transcode.ErrPauseUnsupported }
func (p *planStubProcess) Resume() error         { return nil }

type planStubRunner struct {
	mu     sync.Mutex
	starts [][]string
}

func (r *planStubRunner) Start(cmd transcode.Command) (transcode.Process, error) {
	r.mu.Lock()
	r.starts = append(r.starts, append([]string(nil), cmd.Args...))
	r.mu.Unlock()
	return newPlanStubProcess(), nil
}

func (r *planStubRunner) Run(_ context.Context, cmd transcode.Command) error {
	if cmd.Stdout == nil {
		return nil
	}
	switch {
	case slices.Contains(cmd.Args, "-version"):
		_, _ = io.WriteString(cmd.Stdout, "ffmpeg version 7.1-fake\n")
	case slices.Contains(cmd.Args, "-encoders"):
		_, _ = io.WriteString(cmd.Stdout, "Encoders:\n ------\n V..... libx264 H.264\n A..... aac AAC\n")
	case slices.Contains(cmd.Args, "-hwaccels"):
		_, _ = io.WriteString(cmd.Stdout, "Hardware acceleration methods:\n")
	case slices.Contains(cmd.Args, "-filters"):
		_, _ = io.WriteString(cmd.Stdout, " ... scale V->V\n")
	}
	return nil
}

// parsePlaylistSegmentStarts parses #EXTINF durations from a VOD HLS playlist
// and returns the start time in seconds of each segment index 0..len-1.
func parsePlaylistSegmentStarts(t *testing.T, playlist string) []float64 {
	t.Helper()
	var starts []float64
	var cur float64
	for _, line := range strings.Split(playlist, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "#EXTINF:") {
			continue
		}
		raw := strings.TrimPrefix(line, "#EXTINF:")
		if idx := strings.IndexByte(raw, ','); idx >= 0 {
			raw = raw[:idx]
		}
		dur, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			t.Fatalf("parse #EXTINF %q: %v", line, err)
		}
		starts = append(starts, cur)
		cur += dur
	}
	return starts
}

// TestLocalRecoveryPreservesRemoteSegmentPlan verifies that after mid-stream
// worker loss, local recovery preserves the replaced remote execution's exact
// segment grid — including full-server hardware offload (steady 4 s grid with
// Ramp zero on the wire) when the local transcoder has FastStart enabled, as
// well as specialist executions that carried an authored ramp.
func TestLocalRecoveryPreservesRemoteSegmentPlan(t *testing.T) {
	fastStartCfg := config.Defaults(t.TempDir()).Transcode
	fastStartCfg.FastStart = true
	fastStartCfg.FastStartSegments = 2
	fastStartCfg.FastStartSegment = config.Duration(2 * time.Second)
	fastStartCfg.ABRLadder = false
	fastStartCfg.SpikeGovernor = false
	fastStartCfg.MaxTranscodes = 8

	const (
		titleDuration = 92 * time.Second
		targetSeg     = 10
	)

	cases := []struct {
		name              string
		container         string
		authoredRamp      core.HLSRamp
		wantLocalRamp     core.HLSRamp
		wantSeg10StartSec float64
	}{
		{
			name:              "mpegts-steady-hw-offload",
			container:         "mpegts",
			authoredRamp:      core.HLSRamp{},
			wantLocalRamp:     core.HLSRamp{Version: 1},
			wantSeg10StartSec: 40.0,
		},
		{
			name:              "fmp4-steady-hw-offload",
			container:         "fmp4",
			authoredRamp:      core.HLSRamp{},
			wantLocalRamp:     core.HLSRamp{Version: 1},
			wantSeg10StartSec: 40.0,
		},
		{
			name:              "mpegts-authored-ramp",
			container:         "mpegts",
			authoredRamp:      core.HLSRamp{Version: 1, Segments: 2, Duration: 2 * time.Second},
			wantLocalRamp:     core.HLSRamp{Version: 1, Segments: 2, Duration: 2 * time.Second},
			wantSeg10StartSec: 36.0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			started := time.Now()
			h := newSingleWorkerHarness(t, true)
			ctx, cancel := context.WithTimeout(context.Background(), fixtureExecutionBudget(started, 10*time.Second))
			defer cancel()

			prepared := h.prepareLocalSource(t, ctx)
			q := core.HLSRequest{
				SessionID:       "plan-" + tc.name,
				Info:            core.MediaInfo{Duration: titleDuration, Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}, {Type: "audio", Codec: "aac", Channels: 2}}},
				SegmentDuration: 4 * time.Second,
				Ramp:            tc.authoredRamp,
				Decision:        core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, VideoCodec: "h264", AudioCopy: true, AudioCodec: "aac", Container: tc.container, SubtitleStream: -1},
			}
			session, err := h.front.StartPreparedHLS(ctx, 9, prepared, q)
			if err != nil {
				t.Fatalf("StartPreparedHLS: %v", err)
			}

			// Serve initial segment from the remote worker.
			w0 := httptest.NewRecorder()
			session.ServeSegment(w0, httptest.NewRequest(http.MethodGet, "https://public/seg0", nil).WithContext(ctx), 0)
			if w0.Code != http.StatusOK {
				t.Fatalf("initial segment 0: code=%d", w0.Code)
			}

			// Kill the remote worker mid-stream and drive local recovery.
			h.workerServer.Close()
			// A closed listener is definitive loss evidence and Tick performs
			// the local handoff synchronously.
			if err := h.front.Tick(ctx); err != nil {
				t.Fatalf("local recovery tick: %v", err)
			}
			calls := h.localRecovery.snapshotCalls()
			if len(calls) != 1 {
				t.Fatalf("expected 1 StartLocalRecovery call, got %d", len(calls))
			}

			h.workerEncoder.mu.Lock()
			if len(h.workerEncoder.requests) == 0 {
				h.workerEncoder.mu.Unlock()
				t.Fatal("expected remote worker backend to record initial HLSRequest")
			}
			remoteReq := h.workerEncoder.requests[0]
			h.workerEncoder.mu.Unlock()

			localReq := calls[0].req
			if localReq.Ramp != tc.wantLocalRamp {
				t.Fatalf("local recovery Ramp = %+v, want %+v", localReq.Ramp, tc.wantLocalRamp)
			}

			// Feed both the remote execution's request and the local recovery
			// request into a real transcode.Manager with FastStart enabled, and
			// assert segment N's start time matches exactly.
			cfg := fastStartCfg
			cfg.TempDir = t.TempDir()
			// Discovery checks for a file, but planStubRunner handles every invocation.
			stub := filepath.Join(cfg.TempDir, "media-tool-stub")
			if err := os.WriteFile(stub, nil, 0700); err != nil {
				t.Fatal(err)
			}
			cfg.FFmpegPath, cfg.FFprobePath = stub, stub
			runner := &planStubRunner{}
			tm, err := transcode.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), transcode.WithRunner(runner), transcode.WithoutHWDetection())
			if err != nil {
				t.Fatalf("transcode.New: %v", err)
			}
			t.Cleanup(func() { _ = tm.Close() })

			remotePlanReq := remoteReq
			remotePlanReq.SessionID = "remote-plan-" + tc.name
			remotePlanReq.InputLease = nil
			remotePlanReq.InputURL = "http://127.0.0.1:1/source.mkv"
			remoteSess, err := tm.StartHLS(ctx, remotePlanReq)
			if err != nil {
				t.Fatalf("StartHLS(remote plan): %v", err)
			}
			t.Cleanup(func() { _ = remoteSess.Close() })

			localPlanReq := localReq
			localPlanReq.SessionID = "local-plan-" + tc.name
			localPlanReq.InputLease = nil
			localPlanReq.InputURL = "http://127.0.0.1:1/source.mkv"
			localSess, err := tm.StartHLS(ctx, localPlanReq)
			if err != nil {
				t.Fatalf("StartHLS(local recovery plan): %v", err)
			}
			t.Cleanup(func() { _ = localSess.Close() })

			rw := httptest.NewRecorder()
			remoteSess.ServePlaylist(rw, httptest.NewRequest(http.MethodGet, "/index.m3u8", nil))
			lw := httptest.NewRecorder()
			localSess.ServePlaylist(lw, httptest.NewRequest(http.MethodGet, "/index.m3u8", nil))
			if rw.Code != http.StatusOK || lw.Code != http.StatusOK {
				t.Fatalf("playlist status remote=%d local=%d", rw.Code, lw.Code)
			}

			remoteStarts := parsePlaylistSegmentStarts(t, rw.Body.String())
			localStarts := parsePlaylistSegmentStarts(t, lw.Body.String())
			if len(remoteStarts) <= targetSeg || len(localStarts) <= targetSeg {
				t.Fatalf("expected > %d segments, got remote=%d local=%d", targetSeg, len(remoteStarts), len(localStarts))
			}
			if math.Abs(remoteStarts[targetSeg]-tc.wantSeg10StartSec) > 1e-3 {
				t.Fatalf("remote segment %d start = %.3fs, want %.3fs", targetSeg, remoteStarts[targetSeg], tc.wantSeg10StartSec)
			}
			if math.Abs(localStarts[targetSeg]-remoteStarts[targetSeg]) > 1e-3 {
				t.Fatalf("local recovery segment %d start = %.3fs, want remote start %.3fs (local playlist:\n%s\nremote playlist:\n%s)",
					targetSeg, localStarts[targetSeg], remoteStarts[targetSeg], lw.Body.String(), rw.Body.String())
			}
			if len(localStarts) != len(remoteStarts) {
				t.Fatalf("segment count mismatch: local=%d remote=%d", len(localStarts), len(remoteStarts))
			}
		})
	}
}
