package transcode

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestFailedLiveRedetectionPreservesLiveCaches(t *testing.T) {
	fr := newFakeRunner()
	fr.hwaccels = "Hardware acceleration methods:\nvaapi\n\n"
	fr.filters += " ... scale_vaapi V->V\n"

	toolDir := filepath.Join(t.TempDir(), "tools")
	ff1, fp1 := writeFakeToolPair(t, toolDir)
	tempDir := filepath.Join(t.TempDir(), "tmp")

	m, err := New(
		config.Transcode{
			HWAccel:     AccelVAAPI,
			VAAPIDevice: DefaultVAAPIDevice,
			FFmpegPath:  ff1,
			FFprobePath: fp1,
			TempDir:     tempDir,
		},
		testLogger(t),
		WithRunner(fr),
		withFinder(finder{goos: "linux", exeDir: toolDir, isExec: isExecutable}),
		withDeviceProber(
			func(dev string) bool { return dev == DefaultVAAPIDevice },
			func() []string { return []string{DefaultVAAPIDevice} },
			func(string) string { return "intel" },
		),
		WithBuffering(24*time.Second, 0, 0),
		withPollInterval(5*time.Millisecond),
		WithSegmentTimeout(15*time.Second),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer m.Close()

	st0 := m.hardware()
	decode0, ok := st0.feat.decode.(*decodeProbeCache)
	if !ok || decode0 == nil {
		t.Fatalf("initial state missing decodeProbeCache: %T", st0.feat.decode)
	}
	if st0.vaapiSpeed == nil {
		t.Fatal("initial VA-API state missing vaapiSpeedCache")
	}

	// Idle path: failed live detection keeps previous caches alive.
	badFFmpeg := filepath.Join(t.TempDir(), "does-not-exist-ffmpeg")
	m.UpdateConfig(config.Transcode{
		HWAccel:     AccelVAAPI,
		VAAPIDevice: DefaultVAAPIDevice,
		FFmpegPath:  badFFmpeg,
		FFprobePath: fp1,
		TempDir:     tempDir,
	})
	waitFor(t, "failed live detection completes", func() bool {
		cap := m.Capability()
		return !cap.Testing && cap.Notice != ""
	})

	st1 := m.hardware()
	if st1.vaapiSpeed == nil || st1.vaapiSpeed.ctx.Err() != nil {
		t.Fatalf("live vaapiSpeed cache closed after failed re-detection: err=%v", st1.vaapiSpeed.ctx.Err())
	}
	decode1, _ := st1.feat.decode.(*decodeProbeCache)
	if decode1 == nil || decode1.ctx.Err() != nil {
		t.Fatalf("live decodeProbeCache closed after failed re-detection: err=%v", decode1.ctx.Err())
	}

	// Busy -> idle path: retiring the previous state while a session runs and then
	// closing the session must still keep the live shared caches open.
	sdrInfo := mustParse(t, "mp4_h264_aac.json")
	sdrInfo.Duration = 10 * time.Minute
	sdrDec := Decide(sdrInfo, plexWeb, allow(), Policy{})
	sdrDec.Kind, sdrDec.VideoCopy, sdrDec.VideoCodec = core.DecisionTranscode, false, "h264"
	s := startSession(t, m, core.HLSRequest{
		SessionID: "failed-redetect-busy",
		InputURL:  "http://127.0.0.1:1/source/t",
		Info:      sdrInfo,
		Decision:  sdrDec,
	})
	if r := get(t, s, 0); r.Code != 200 {
		t.Fatalf("session segment 0: %d %s", r.Code, r.Body.String())
	}
	badFFmpeg2 := filepath.Join(t.TempDir(), "does-not-exist-ffmpeg-2")
	m.UpdateConfig(config.Transcode{
		HWAccel:     AccelVAAPI,
		VAAPIDevice: DefaultVAAPIDevice,
		FFmpegPath:  badFFmpeg2,
		FFprobePath: fp1,
		TempDir:     tempDir,
	})
	waitFor(t, "second failed live detection completes", func() bool {
		cap := m.Capability()
		return !cap.Testing && strings.Contains(cap.Notice, "does-not-exist-ffmpeg-2")
	})
	s.Close()
	waitFor(t, "retired hardware drained after session close", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.retired) == 0
	})

	st2 := m.hardware()
	if st2.vaapiSpeed == nil || st2.vaapiSpeed.ctx.Err() != nil {
		t.Fatalf("live vaapiSpeed cache closed after retired drain: err=%v", st2.vaapiSpeed.ctx.Err())
	}
	decode2, _ := st2.feat.decode.(*decodeProbeCache)
	if decode2 == nil || decode2.ctx.Err() != nil {
		t.Fatalf("live decodeProbeCache closed after retired drain: err=%v", decode2.ctx.Err())
	}
}

func TestLiveHardwareRedetectRTXRaces(t *testing.T) {
	fr := newFakeRunner()
	toolDir := filepath.Join(t.TempDir(), "tools")
	ff, fp := writeFakeToolPair(t, toolDir)
	tempDir := filepath.Join(t.TempDir(), "tmp")

	m, err := New(
		config.Transcode{
			HWAccel:     AccelNone,
			FFmpegPath:  ff,
			FFprobePath: fp,
			TempDir:     tempDir,
		},
		testLogger(t),
		WithRunner(fr),
		withFinder(finder{goos: "linux", exeDir: toolDir, isExec: isExecutable}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer m.Close()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = m.EnhancementStatus()
			}
		}
	}()

	for i := 0; i < 20; i++ {
		mode := AccelNone
		execPath := "NVEncC64.exe"
		if i%2 == 1 {
			mode = "auto"
			execPath = filepath.Join(tempDir, "nvencc.exe")
		}
		m.UpdateConfig(config.Transcode{
			HWAccel:     mode,
			FFmpegPath:  ff,
			FFprobePath: fp,
			TempDir:     tempDir,
			RTXVideo:    config.RTXVideo{ExecutablePath: execPath},
		})
		time.Sleep(time.Millisecond)
	}
	waitFor(t, "rtx live redetect settles", func() bool {
		return !m.Capability().Testing
	})
	close(stop)
	wg.Wait()
}

func TestQSVEncoderUnsupportedDoesNotAbortWorkingQSV(t *testing.T) {
	fr := newFakeRunner()
	fr.encoders += " V..... hevc_qsv             HEVC (Intel Quick Sync Video acceleration) (codec hevc)\n"
	fr.filters += " ... deinterlace_qsv V->V\n"

	fr.runFunc = func(_ context.Context, cmd Command) error {
		enc := argValue(cmd.Args, "-c:v")
		if strings.Contains(argValue(cmd.Args, "-vf"), "deinterlace_qsv") {
			return nil
		}
		// Simulate working QSV GPU where look-ahead or HEVC encoder returns an
		// MFX encoder error containing both "MFX" and "unsupported", NOT an
		// MFX session initialization failure.
		if enc == "h264_qsv" && hasArg(cmd.Args, "-look_ahead") {
			if cmd.Stderr != nil {
				_, _ = io.WriteString(cmd.Stderr, "[h264_qsv @ 0x55f8] Error initializing the MFX video encoder: unsupported (-3)\n")
			}
			return errors.New("exit status 1")
		}
		if enc == "hevc_qsv" {
			if cmd.Stderr != nil {
				_, _ = io.WriteString(cmd.Stderr, "[hevc_qsv @ 0x55f8] MFXVideoENCODE_Query: unsupported (-3)\n")
			}
			return errors.New("exit status 1")
		}
		return errUnhandled
	}

	f := features{
		encoders: map[string]bool{"h264_qsv": true, "hevc_qsv": true},
		filters:  map[string]bool{"deinterlace_qsv": true},
	}
	hw, unsupportedErr := detector(fr, "linux").detectQSVDevice(context.Background(), DefaultVAAPIDevice, f)
	if unsupportedErr != nil {
		t.Fatalf("unexpected unsupportedErr = %v; encoder-level MFX unsupported must not abort QSV", unsupportedErr)
	}
	if !contains(hw.Encoders, "h264_qsv") {
		t.Fatalf("h264_qsv missing from Encoders: %+v", hw)
	}
	if got := hw.QSVQualityModes["h264_qsv"]; len(got) == 0 || got[0] != qsvICQ {
		t.Fatalf("h264_qsv quality modes = %v, want %q first", got, qsvICQ)
	}
	if !hw.QSVDeinterlace {
		t.Fatalf("QSVDeinterlace = false; working h264_qsv must still probe deinterlace_qsv")
	}
}

func TestQSVAutoFallbackReasonWhenVAAPIAlsoFails(t *testing.T) {
	fr := newFakeRunner()
	fr.hwaccels = "Hardware acceleration methods:\nqsv\nvaapi\n\n"
	fr.runFunc = func(_ context.Context, cmd Command) error {
		if argValue(cmd.Args, "-f") == "lavfi" {
			enc := argValue(cmd.Args, "-c:v")
			switch {
			case enc == "h264_nvenc" || enc == "hevc_nvenc":
				return errors.New("exit status 1")
			case strings.HasSuffix(enc, "_qsv"):
				if cmd.Stderr != nil {
					_, _ = io.WriteString(cmd.Stderr, "[h264_qsv @ 0x55f8] Error initializing an internal MFX session: unsupported (-9)\n")
				}
				return errors.New("exit status 1")
			case strings.HasSuffix(enc, "_vaapi"):
				if cmd.Stderr != nil {
					_, _ = io.WriteString(cmd.Stderr, "Failed to initialise VAAPI connection: -1 (unknown libva error).\n")
				}
				return errors.New("exit status 1")
			}
		}
		return errUnhandled
	}

	toolDir := filepath.Join(t.TempDir(), "tools")
	writeFakeToolPair(t, toolDir)
	m, err := New(
		config.Transcode{HWAccel: "auto", TempDir: filepath.Join(t.TempDir(), "tmp")},
		testLogger(t),
		WithRunner(fr),
		withFinder(finder{goos: "linux", exeDir: toolDir, isExec: isExecutable}),
		withDeviceProber(
			func(dev string) bool { return dev == DefaultVAAPIDevice },
			func() []string { return []string{DefaultVAAPIDevice} },
			func(string) string { return "intel" },
		),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer m.Close()

	if hw := m.HWAccel(); hw.Name != AccelNone {
		t.Fatalf("HWAccel = %+v, want none", hw)
	}
	reason := m.Capability().Reason
	if strings.Contains(reason, "Switch Hardware acceleration to VA-API") {
		t.Fatalf("auto-mode fallback reason misleadingly tells user to switch to VA-API after VA-API already failed: %q", reason)
	}
	if !strings.Contains(reason, "VA-API") || !strings.Contains(reason, "CPU") {
		t.Fatalf("auto-mode fallback reason = %q, expected explanation mentioning VA-API and CPU", reason)
	}
}

func TestLiveHardwareSwapDoesNotCloseOldCachesDuringInFlightSessionStart(t *testing.T) {
	fr := newFakeRunner()
	fr.hwaccels = "Hardware acceleration methods:\nvaapi\n\n"
	fr.filters += " ... scale_vaapi V->V\n"
	toolDir := filepath.Join(t.TempDir(), "tools")
	ff, fp := writeFakeToolPair(t, toolDir)
	tempDir := filepath.Join(t.TempDir(), "tmp")

	const (
		dev1 = "/dev/dri/renderD128"
		dev2 = "/dev/dri/renderD129"
	)

	m, err := New(
		config.Transcode{
			HWAccel:     AccelVAAPI,
			VAAPIDevice: dev1,
			FFmpegPath:  ff,
			FFprobePath: fp,
			TempDir:     tempDir,
		},
		testLogger(t),
		WithRunner(fr),
		withFinder(finder{goos: "linux", exeDir: toolDir, isExec: isExecutable}),
		withDeviceProber(
			func(dev string) bool { return dev == dev1 || dev == dev2 },
			func() []string { return []string{dev1, dev2} },
			func(string) string { return "intel" },
		),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer m.Close()

	st0 := m.hardware()
	decode0, _ := st0.feat.decode.(*decodeProbeCache)
	if st0.vaapiSpeed == nil || decode0 == nil {
		t.Fatal("expected initial vaapiSpeed and decodeProbeCache")
	}

	// Simulate StartHLS reserving an encoderLifetime before m.sessions[id] is
	// registered and before life.beginRun() has set life.encoding = true.
	life, err := m.reservePlaybackEncoder(context.Background())
	if err != nil {
		t.Fatalf("reservePlaybackEncoder: %v", err)
	}
	var releaseLifeOnce sync.Once
	releaseLife := func() {
		releaseLifeOnce.Do(func() {
			life.seal()
			life.finishWork()
		})
	}
	defer releaseLife()

	m.UpdateConfig(config.Transcode{
		HWAccel:     AccelVAAPI,
		VAAPIDevice: dev2,
		FFmpegPath:  ff,
		FFprobePath: fp,
		TempDir:     tempDir,
	})
	waitFor(t, "swap to dev2 completes", func() bool {
		return !m.Capability().Testing && m.HWAccel().Device == dev2
	})

	if st0.vaapiSpeed.ctx.Err() != nil {
		t.Fatalf("old vaapiSpeed closed while encoderLifetime is in flight: %v", st0.vaapiSpeed.ctx.Err())
	}
	if decode0.ctx.Err() != nil {
		t.Fatalf("old decodeProbeCache closed while encoderLifetime is in flight: %v", decode0.ctx.Err())
	}

	// Retiring the encoderLifetime should drain retired hardware states once idle.
	releaseLife()
	select {
	case <-life.EncoderDone():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for encoderLifetime retirement")
	}
	waitFor(t, "old hardware caches closed after encoderLifetime retires", func() bool {
		return st0.vaapiSpeed.ctx.Err() != nil && decode0.ctx.Err() != nil
	})
}

func TestRetestForceDecodePreservedAcrossOverlappingUpdateConfig(t *testing.T) {
	fr := newFakeRunner()
	fr.hwaccels = "Hardware acceleration methods:\nvaapi\n\n"
	toolDir := filepath.Join(t.TempDir(), "tools")
	ff, fp := writeFakeToolPair(t, toolDir)
	tempDir := filepath.Join(t.TempDir(), "tmp")

	const (
		dev1 = "/dev/dri/renderD128"
		dev2 = "/dev/dri/renderD129"
	)

	var blockFirstRetest atomic.Bool
	retestEntered := make(chan struct{})
	var retestOnce sync.Once
	fr.runFunc = func(ctx context.Context, cmd Command) error {
		if blockFirstRetest.Load() && hasArg(cmd.Args, "-encoders") {
			retestOnce.Do(func() { close(retestEntered) })
			<-ctx.Done()
			return ctx.Err()
		}
		return errUnhandled
	}

	m, err := New(
		config.Transcode{
			HWAccel:     AccelVAAPI,
			VAAPIDevice: dev1,
			FFmpegPath:  ff,
			FFprobePath: fp,
			TempDir:     tempDir,
		},
		testLogger(t),
		WithRunner(fr),
		withFinder(finder{goos: "linux", exeDir: toolDir, isExec: isExecutable}),
		withDeviceProber(
			func(dev string) bool { return dev == dev1 || dev == dev2 },
			func() []string { return []string{dev1, dev2} },
			func(string) string { return "intel" },
		),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer m.Close()

	blockFirstRetest.Store(true)
	m.RetestHardware()
	select {
	case <-retestEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for RetestHardware to enter probe")
	}

	// Overlapping UpdateConfig cancels the RetestHardware probe with forceDecode=false.
	blockFirstRetest.Store(false)
	m.UpdateConfig(config.Transcode{
		HWAccel:     AccelVAAPI,
		VAAPIDevice: dev2,
		FFmpegPath:  ff,
		FFprobePath: fp,
		TempDir:     tempDir,
	})
	waitFor(t, "overlapping UpdateConfig completes", func() bool {
		return !m.Capability().Testing && m.HWAccel().Device == dev2
	})

	decode, ok := m.hardware().feat.decode.(*decodeProbeCache)
	if !ok || decode == nil {
		t.Fatalf("missing decodeProbeCache: %T", m.hardware().feat.decode)
	}
	if !decode.retestAll {
		t.Fatal("decodeProbeCache.retestAll = false; overlapping UpdateConfig dropped RetestHardware's forced decode retest")
	}
}
