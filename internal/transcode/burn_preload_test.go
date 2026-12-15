package transcode

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

func TestTextBurnFilterUsesStandaloneTrack(t *testing.T) {
	info := mustParse(t, "mkv_pgs.json")
	d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerMatroska, VideoCodec: "h264", AudioStream: 1, AudioCopy: true, SubtitleStream: 5, BurnSubtitles: true}
	spec := baseSpec(info, d)
	spec.TextBurnPath = "/tmp/sess/burn-track.srt"
	spec.TextBurnFonts = "/tmp/sess/fonts"
	args := buildArgs(spec)
	if got := argValue(args, "-i"); got != spec.Input {
		t.Fatal("main FFmpeg input changed")
	}
	graph := filterGraph(args)
	if !strings.Contains(graph, "subtitles=filename="+escapeFilterValue(spec.TextBurnPath)) ||
		!strings.Contains(graph, ":fontsdir="+escapeFilterValue(spec.TextBurnFonts)) ||
		strings.Contains(graph, spec.Input) || strings.Contains(graph, ":si=") {
		t.Fatalf("the subtitles filter did not use only the standalone track: %s", graph)
	}
}

func TestPrepareTextBurnReusesAuthoredSubtitleCache(t *testing.T) {
	m := &Manager{}
	dir := t.TempDir()
	input := filepath.Join(dir, "media.mkv")
	file := testMKV(t, nil, nil)
	if err := os.WriteFile(input, file, 0o600); err != nil {
		t.Fatal(err)
	}
	const release = "release"
	ctx := WithSubtitleSource(context.Background(), release)
	subtitle := []byte(subtitles.ASSHeader + `Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,{\pos(1,2)}Title` + "\n")
	if _, err := m.ExtractAuthoredSubtitle(ctx, 2, "ass", func(context.Context) ([]byte, error) {
		return subtitle, nil
	}); err != nil {
		t.Fatal(err)
	}
	info := core.MediaInfo{Container: ContainerMatroska, Streams: []core.StreamInfo{{Index: 0, Type: "video"}, {Index: 2, Type: "subtitle", Codec: "ass"}}}
	spec := baseSpec(info, core.Decision{BurnSubtitles: true, SubtitleStream: 2})
	spec.Input = input
	// The Manager has no runner. Burn-in must share the authored cache and
	// read only attachment metadata from the input.
	if err := m.prepareTextBurn(ctx, &spec, "", dir, release, time.Second); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(spec.TextBurnPath)
	if err != nil || string(got) != string(subtitle) {
		t.Fatalf("staged subtitle = %q, %v", got, err)
	}
}

func TestColdHLSCancelStopsUnindexedTextBurnScan(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fr := newFakeRunner()
	fr.runFunc = func(scanCtx context.Context, cmd Command) error {
		if argValue(cmd.Args, "-c:s") != "copy" || argValue(cmd.Args, "-f") != "ass" {
			return errUnhandled
		}
		if deadline, ok := scanCtx.Deadline(); !ok || time.Until(deadline) > burnSubtitleStageTimeout {
			return errors.New("fallback scan has no staging deadline")
		}
		cancel()
		if err := scanCtx.Err(); err != nil {
			return err
		}
		return errors.New("fallback scan outlived its canceled start request")
	}
	m := newTestManager(t, fr, config.Transcode{})
	input := filepath.Join(t.TempDir(), "uncued.mkv")
	header := ebmlEl(mkvEBML, 0, ebmlS(0x4282, "matroska"))
	cluster := ebmlEl(mkvCluster, 0, ebmlU(mkvTimestamp, 0))
	file := append(header, ebmlEl(mkvSegment, 0, cluster)...)
	if err := os.WriteFile(input, file, 0o600); err != nil {
		t.Fatal(err)
	}
	req := core.HLSRequest{
		InputURL: input,
		Info:     mustParse(t, "mkv_pgs.json"),
		Decision: core.Decision{Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "h264",
			AudioStream: 1, AudioCopy: true, SubtitleStream: 5, BurnSubtitles: true},
	}
	if _, err := m.StartHLS(ctx, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("cold HLS start = %v, want scan cancellation", err)
	}
}

// flowLease models the encoder input scope: flowing = completed writes are
// advancing; held = a write is pending on a reader that stopped reading.
type flowLease struct{ flowing, held atomic.Bool }

func (f *flowLease) EncoderInputFlowingSince(time.Time) bool {
	return f.flowing.Load() || f.held.Load()
}
func (f *flowLease) EncoderInputWroteSince(time.Time) bool { return f.flowing.Load() }

func burnWatchSession(t *testing.T, burn bool, flowing bool, age time.Duration, frames int64) (*Session, *run, *flowLease) {
	t.Helper()
	m := newTestManager(t, newFakeRunner(), config.Transcode{})
	m.opts.stallTimeout = time.Second
	lease := &flowLease{}
	lease.flowing.Store(flowing)
	proc := &fakeProc{done: make(chan struct{}), kill: make(chan struct{})}
	go func() { <-proc.kill; close(proc.done) }()
	t.Cleanup(proc.Stop)
	r := &run{started: time.Now().Add(-age), proc: proc}
	r.progress.Frame = frames
	r.textBurn = burn
	r.burnInput = consumedInput{lease: lease}
	s := &Session{m: m, log: slog.Default(), cur: r, inflight: map[int]int{0: 1}}
	return s, r, lease
}

// stalledAfter runs the watchdog once to arm it, then again after the stall
// timeout has passed, and reports whether the run was marked stalled.
func stalledAfter(s *Session, r *run) bool {
	var w runWatchdog
	w.check(s, r)
	w.at = w.at.Add(-2 * s.m.opts.stallTimeout)
	w.check(s, r)
	return r.stalled
}

func TestBurnPreloadNotStalledWhileInputFlows(t *testing.T) {
	s, r, _ := burnWatchSession(t, true, true, 40*time.Second, 0)
	if stalledAfter(s, r) {
		t.Fatal("text-burn run with no frames was stalled while its input still flows")
	}
}

func TestBurnPreloadStalledWhenInputStops(t *testing.T) {
	s, r, _ := burnWatchSession(t, true, false, 40*time.Second, 0)
	if !stalledAfter(s, r) {
		t.Fatal("text-burn run whose input stopped was not stalled")
	}
}

func TestBurnPreloadStalledAfterCap(t *testing.T) {
	s, r, _ := burnWatchSession(t, true, true, time.Minute, 0)
	var w runWatchdog
	w.check(s, r)
	w.at = w.at.Add(-2 * s.m.opts.stallTimeout)
	w.check(s, r)
	if r.stalled {
		t.Fatal("text-burn run stalled before the cap")
	}
	r.started = time.Now().Add(-burnPreloadGrace)
	w.check(s, r)
	if !r.stalled {
		t.Fatal("text-burn run past the grace cap was not stalled")
	}
}

func TestBurnPreloadGraceOnlyBeforeFirstFrame(t *testing.T) {
	s, r, _ := burnWatchSession(t, true, true, 40*time.Second, 5)
	if !stalledAfter(s, r) {
		t.Fatal("run with frames kept the preload grace")
	}
	s, r, _ = burnWatchSession(t, true, true, 40*time.Second, 0)
	r.produced = 1
	if !stalledAfter(s, r) {
		t.Fatal("run with a segment kept the preload grace")
	}
	s, r, _ = burnWatchSession(t, false, true, 40*time.Second, 0)
	if !stalledAfter(s, r) {
		t.Fatal("run without text burn got the preload grace")
	}
}

func TestBurnPreloadHardwareStartupKeepsHW(t *testing.T) {
	for _, tc := range []struct {
		name         string
		burn         bool
		flowing      bool
		disableStall bool
		failed       bool
	}{
		{name: "burn flowing", burn: true, flowing: true},
		{name: "burn flowing with stall detection disabled", burn: true, flowing: true, disableStall: true},
		{name: "burn stopped", burn: true, failed: true},
		{name: "no burn", flowing: true, failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, r, _ := burnWatchSession(t, tc.burn, tc.flowing, 20*time.Second, 0)
			s.proto = "dash"
			s.m.opts.manifestWait = 10 * time.Second
			s.m.opts.segmentTimeout = 10 * time.Second
			if tc.disableStall {
				s.m.opts.stallTimeout = 0
			}
			r.hw = true
			var w runWatchdog
			w.check(s, r)
			if got := r.hardwareFailure != ""; got != tc.failed || r.stalled != tc.failed || s.forceCPU {
				t.Fatalf("hardware failure = %q, stalled = %v, forceCPU = %v; want failure/stall %v and device failover", r.hardwareFailure, r.stalled, s.forceCPU, tc.failed)
			}
		})
	}
}

// A wedged ffmpeg that stopped reading leaves a source write held: that is not
// a preload, so the stall must still fire.
func TestBurnPreloadStalledOnHeldWriteOnly(t *testing.T) {
	s, r, lease := burnWatchSession(t, true, false, 40*time.Second, 0)
	lease.held.Store(true)
	if !stalledAfter(s, r) {
		t.Fatal("text-burn run with only a held write (reader stopped) was not stalled")
	}
}
