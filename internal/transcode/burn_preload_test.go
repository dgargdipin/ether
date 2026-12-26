package transcode

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	if err := m.prepareTextBurn(ctx, &spec, "", dir, release, time.Second, nil); err != nil {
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

type burnCooldownLease struct {
	core.EncoderInputLease
	read func() error
}

func (s burnCooldownLease) SubtitleInputCooldown(string) func() error { return s.read }

func TestTextBurnPreservesProviderCooldownWithoutRestartingScan(t *testing.T) {
	for _, indexedPause := range []bool{true, false} {
		t.Run(map[bool]string{true: "indexed read", false: "ffmpeg scan"}[indexedPause], func(t *testing.T) {
			pause := &core.SourceCooldownError{Account: "fixture", Until: time.Now().Add(4 * time.Minute), Cause: core.ErrSourceUnavailable}
			var cooling atomic.Bool
			var indexedReads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				indexedReads.Add(1)
				if r.URL.Query().Get("subtitle") != "1" || r.URL.Query().Get("background") != "1" || r.Header.Get(core.EncoderInputScopeHeader) != "test-scope" {
					t.Error("indexed read lost its subtitle lane or encoder scope")
				}
				if indexedPause {
					cooling.Store(true)
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			}))
			defer server.Close()

			lease := burnCooldownLease{read: func() error {
				if cooling.Load() {
					return pause
				}
				return nil
			}}
			fr := newFakeRunner()
			scans := 0
			fr.runFunc = func(_ context.Context, cmd Command) error {
				scans++
				u, err := url.Parse(argValue(cmd.Args, "-i"))
				if err != nil || u.Query().Get("subtitle") != "1" || u.Query().Has("background") ||
					!strings.Contains(argValue(cmd.Args, "-headers"), core.EncoderInputScopeHeader+": test-scope") {
					t.Error("FFmpeg scan lost its scoped subtitle input or foreground lane")
				}
				cooling.Store(true)
				return errors.New("input/output error")
			}
			m := &Manager{runner: fr}
			info := core.MediaInfo{Container: ContainerMatroska, Streams: []core.StreamInfo{{Index: 0, Type: "video"}, {Index: 2, Type: "subtitle", Codec: "subrip"}}}
			spec := baseSpec(info, core.Decision{BurnSubtitles: true, SubtitleStream: 2})
			spec.Input = server.URL + "/src/play/generation"
			spec.InputScopeHeaders = map[string]string{core.EncoderInputScopeHeader: "test-scope"}
			err := m.prepareTextBurn(t.Context(), &spec, "ffmpeg", t.TempDir(), "release", time.Second, lease)
			if !errors.Is(err, pause) || !core.SourceRetryAt(err).Equal(pause.Until) {
				t.Fatalf("subtitle staging error = %v, want %v", err, pause)
			}
			wantScans := 1
			if indexedPause {
				wantScans = 0
			}
			if indexedReads.Load() != 1 || scans != wantScans || spec.TextBurnPath != "" {
				t.Fatalf("indexed reads=%d scans=%d staged=%t", indexedReads.Load(), scans, spec.TextBurnPath != "")
			}
		})
	}
}

// flowLease models the encoder input scope: flowing = completed writes are
// advancing; held = a write is pending on a reader that stopped reading.
type flowLease struct{ flowing, held, waiting atomic.Bool }

func (f *flowLease) EncoderInputFlowingSince(time.Time) bool {
	return f.flowing.Load() || f.held.Load()
}
func (f *flowLease) EncoderInputWroteSince(time.Time) bool { return f.flowing.Load() }
func (f *flowLease) EncoderInputWaitingForData() bool {
	return f.waiting.Load() && !f.held.Load()
}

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

func TestHardwareDASHStartupExcludesInputWait(t *testing.T) {
	s, r, lease := burnWatchSession(t, false, false, 12*time.Second, 0)
	s.proto = core.ProtocolDASH
	s.m.opts.manifestWait = 15 * time.Second
	s.m.opts.segmentTimeout = 45 * time.Second
	r.hw = true
	r.spec.Accel.Name = AccelQSV
	r.inputWait = lease
	lease.waiting.Store(true)

	var w runWatchdog
	w.check(s, r)
	route := routeFor(r.spec.Accel)
	if r.stalled || r.hardwareFailure != "" || s.gpuFailover.failed[route] {
		t.Fatal("the slow source caused hardware failover")
	}

	// Input becomes available. The encoder still gets its startup budget.
	lease.waiting.Store(false)
	lease.flowing.Store(true)
	w.check(s, r)
	if r.stalled || r.hardwareFailure != "" || s.gpuFailover.failed[route] {
		t.Fatal("the encoder inherited time spent waiting for input")
	}

	// The input remains available, but FFmpeg delivers no fragment.
	r.started = r.started.Add(-8 * time.Second)
	w.check(s, r)
	if !r.stalled || r.hardwareFailure == "" || !s.gpuFailover.failed[route] {
		t.Fatal("the encoder did not fail over after spending its startup budget")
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
