package transcode

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestContinuousDecoderNeverMixesHardwareStateAndFFmpegBinary(t *testing.T) {
	base := newFakeRunner()
	rr := &recordingStartRunner{fakeRunner: base}

	root := t.TempDir()
	ffVT, fpVT := writeFakeToolPair(t, filepath.Join(root, "vt"))
	ffCPU, fpCPU := writeFakeToolPair(t, filepath.Join(root, "cpu"))

	m, err := New(
		config.Transcode{HWAccel: AccelNone, FFmpegPath: ffCPU, FFprobePath: fpCPU, TempDir: filepath.Join(root, "tmp")},
		testLogger(t),
		WithRunner(rr),
		withFinder(finder{goos: "darwin", exeDir: filepath.Dir(ffCPU), isExec: isExecutable}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer m.Close()

	stVT := &hardwareState{
		ffmpeg:  ffVT,
		ffprobe: fpVT,
		hw:      core.HWAccel{Name: AccelVideoToolbox, Encoders: []string{"h264_videotoolbox"}},
		feat:    testFeatures(),
	}
	stCPU := &hardwareState{
		ffmpeg:  ffCPU,
		ffprobe: fpCPU,
		hw:      core.HWAccel{Name: AccelNone, Encoders: []string{"libx264"}},
		feat:    testFeatures(),
	}
	m.state.Store(stVT)

	// Rapidly alternate m.state between VideoToolbox (ffVT) and CPU (ffCPU)
	// while starting non-live decoders. Every launched Command must pair
	// "-hwaccel videotoolbox" exclusively with ffVT, never with ffCPU.
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; !stop.Load(); i++ {
			if i%2 == 0 {
				m.state.Store(stCPU)
			} else {
				m.state.Store(stVT)
			}
		}
	}()
	defer func() {
		stop.Store(true)
		<-done
	}()

	src := filepath.Join(root, "input.mp4")
	req := DecoderRequest{
		InputURL: src,
		Format:   RawFormat{Width: 1280, Height: 720, FPSNum: 24, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"},
	}

	for range 120 {
		d, err := m.StartDecoder(context.Background(), req)
		if err == nil && d != nil {
			d.Close()
		}
	}

	rr.mu.Lock()
	paths := append([]string(nil), rr.startPaths...)
	argsList := append([][]string(nil), rr.startArgs...)
	rr.mu.Unlock()
	if len(paths) == 0 {
		t.Fatal("expected recorded decoder starts")
	}
	for i, path := range paths {
		hasVT := argValue(argsList[i], "-hwaccel") == "videotoolbox"
		if hasVT && path != ffVT {
			t.Fatalf("decoder start %d mixed -hwaccel videotoolbox with non-VT binary %q (want %q): %v", i, path, ffVT, argsList[i])
		}
		if !hasVT && path != ffCPU {
			t.Fatalf("decoder start %d mixed CPU args with VT binary %q (want %q): %v", i, path, ffCPU, argsList[i])
		}
	}
}

func TestContinuousRTXMuxUsesEncoderPinnedHardwareState(t *testing.T) {
	base := newFakeRunner()
	rr := &recordingStartRunner{fakeRunner: base}
	root := t.TempDir()
	ff, fp := writeFakeToolPair(t, filepath.Join(root, "tools"))
	m, err := New(
		config.Transcode{HWAccel: AccelNone, FFmpegPath: ff, FFprobePath: fp, TempDir: filepath.Join(root, "tmp")},
		testLogger(t),
		WithRunner(rr),
		withFinder(finder{goos: "linux", exeDir: filepath.Dir(ff), isExec: isExecutable}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer m.Close()

	stPinned := &hardwareState{
		ffmpeg: "/pinned/ffmpeg",
		hw:     core.HWAccel{Name: AccelNVENC, Encoders: []string{"h264_nvenc"}},
		feat:   features{inputThreadQueue: true},
	}
	stSwapped := &hardwareState{
		ffmpeg: "/swapped/ffmpeg",
		hw:     core.HWAccel{Name: AccelNone, Encoders: []string{"libx264"}},
		feat:   features{inputThreadQueue: false},
	}
	// Manager swaps to a different FFmpeg snapshot without inputThreadQueue,
	// while the running continuousEncoder stays pinned to stPinned.
	m.state.Store(stSwapped)

	h264Sock, err := newRawSocket()
	if err != nil {
		t.Fatal(err)
	}
	defer h264Sock.close()
	audioSock, err := newRawSocket()
	if err != nil {
		t.Fatal(err)
	}
	defer audioSock.close()

	e := &continuousEncoder{
		m:  m,
		hw: stPinned,
		req: EncoderRequest{
			Source:          RawFormat{Width: 1280, Height: 720, FPSNum: 24, FPSDen: 1},
			SegmentDuration: 4 * time.Second,
			DVRWindow:       30 * time.Second,
		},
	}
	plan := continuousRTXPlan{audioKbps: 128}
	args := e.rtxMuxArgsFor(e.hardware(), plan, h264Sock, audioSock, "http://127.0.0.1:9999/", 0, 0)
	if !slices.Contains(args, "-thread_queue_size") {
		t.Fatalf("RTX mux args missed pinned hardwareState inputThreadQueue=true after Manager swap: %s", strings.Join(args, " "))
	}
}
