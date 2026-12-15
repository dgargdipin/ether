package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestQSVProbedArgumentSelection(t *testing.T) {
	for _, enc := range []string{"h264_qsv", "hevc_qsv", "av1_qsv"} {
		for _, best := range []string{qsvLA, qsvICQ, qsvVBR, "unavailable"} {
			t.Run(enc+"/"+best, func(t *testing.T) {
				fr := newFakeRunner()
				fr.runFunc = func(_ context.Context, cmd Command) error {
					if argValue(cmd.Args, "-c:v") != enc {
						return errUnhandled
					}
					mode := qsvVBR
					if hasArg(cmd.Args, "-global_quality") {
						mode = qsvICQ
					}
					if argValue(cmd.Args, "-look_ahead") == "1" {
						mode = qsvLA
					}
					if best == "unavailable" || (best == qsvICQ && mode == qsvLA) || (best == qsvVBR && mode != qsvVBR) {
						return errors.New("invalid video parameters (-15)")
					}
					return nil
				}
				hw := detector(fr, "linux").detectQSV(context.Background(), "/dev/dri/renderD129", features{encoders: map[string]bool{enc: true}})
				if best == "unavailable" {
					if len(hw.Encoders) != 0 {
						t.Fatal(hw)
					}
					return
				}
				if hw.Device != "/dev/dri/renderD129" || !contains(hw.Encoders, enc) || hw.QSVQualityModes[enc][0] != best {
					t.Fatal(hw)
				}
				for _, quality := range []bool{true, false} {
					spec := runSpec{Accel: hw, Rate: rateControl{Quality: quality, TargetKbps: 1800, MaxrateKbps: 2400, BufsizeKbps: 19200}}
					args := planEncodeArgs(spec, picturePlan{w: 1280, h: 720}, enc, strings.TrimSuffix(enc, "_qsv"), false)
					want := best
					if !quality {
						want = qsvVBR
					}
					if got := qsvMode(spec, enc); got != want {
						t.Fatalf("mode %s want %s", got, want)
					}
					if hasArg(args, "-global_quality") != (want != qsvVBR) || hasArg(args, "-look_ahead") != (want == qsvLA) {
						t.Fatal(args)
					}
					mustContain(t, args, "-maxrate 2400k", "-bufsize 19200k")
					// The actual encoder arguments must also be in the startup probe.
					if !strings.Contains(joined(qsvProbeArgs(hw.Device, enc, want)), joined(args)) {
						t.Fatal("probe drift", args)
					}
				}
			})
		}
	}
}

func TestQSVProbeCachesCodecsIndependently(t *testing.T) {
	fr := newFakeRunner()
	fr.runFunc = func(_ context.Context, cmd Command) error {
		if argValue(cmd.Args, "-c:v") == "hevc_qsv" && hasArg(cmd.Args, "-look_ahead") {
			return errors.New("unsupported")
		}
		return errUnhandled
	}
	f := features{encoders: map[string]bool{"h264_qsv": true, "hevc_qsv": true, "av1_qsv": true}}
	hw := detector(fr, "linux").detectQSV(context.Background(), DefaultVAAPIDevice, f)
	if hw.QSVQualityModes["h264_qsv"][0] != qsvLA || hw.QSVQualityModes["hevc_qsv"][0] != qsvICQ || hw.QSVQualityModes["av1_qsv"][0] != qsvLA {
		t.Fatal(hw)
	}
}

func TestQSVDeinterlaceRequiresExecutionProbe(t *testing.T) {
	f := features{encoders: map[string]bool{"h264_qsv": true}, filters: map[string]bool{"deinterlace_qsv": true}}
	fr := newFakeRunner()
	fr.runFunc = func(_ context.Context, cmd Command) error {
		if strings.Contains(argValue(cmd.Args, "-vf"), "deinterlace_qsv") {
			return nil
		}
		return errUnhandled
	}
	hw := detector(fr, "windows").detectQSV(context.Background(), "", f)
	if !hw.QSVDeinterlace {
		t.Fatal("successful QSV deinterlace graph was not admitted")
	}
	fr.runFunc = func(_ context.Context, cmd Command) error {
		if strings.Contains(argValue(cmd.Args, "-vf"), "deinterlace_qsv") {
			return errors.New("unsupported filter/device pair")
		}
		return errUnhandled
	}
	if hw := detector(fr, "windows").detectQSV(context.Background(), "", f); hw.QSVDeinterlace {
		t.Fatal("failed QSV deinterlace graph was admitted")
	}
}

func TestSessionQSVRuntimeRetry(t *testing.T) {
	for _, tc := range []struct {
		name, first, next string
		failAll           bool
		starts            int
	}{
		{"lookahead to ICQ", qsvLA, qsvICQ, false, 2},
		{"ICQ to VBR", qsvICQ, qsvVBR, false, 2},
		{"only cached lookahead", qsvLA, qsvICQ, false, 2},
		{"live lookahead to ICQ", qsvLA, qsvICQ, false, 2},
		{"bounded retry then CPU", qsvLA, qsvICQ, true, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := newFakeRunner()
			fr.failStart = func(args []string) (string, bool) {
				if argValue(args, "-c:v") != "h264_qsv" {
					return "", false
				}
				mode := qsvVBR
				if hasArg(args, "-global_quality") {
					mode = qsvICQ
				}
				if hasArg(args, "-look_ahead") {
					mode = qsvLA
				}
				if tc.failAll || mode == tc.first {
					return "[h264_qsv] Error initializing the encoder: invalid video parameters (-15)", true
				}
				return "", false
			}
			m := newTestManager(t, fr, config.Transcode{HWAccel: AccelQSV})
			// Force the initial choice for both rate plans so this regression covers
			// the process retry regardless of the request's buffering policy.
			m.editTestState(func(st *hardwareState) {
				st.hw.QSVQualityModes["h264_qsv"] = []string{tc.first, tc.next}
				st.hw.QSVBitrateModes["h264_qsv"] = []string{tc.first, tc.next}
				if tc.name == "only cached lookahead" {
					st.hw.QSVQualityModes["h264_qsv"] = []string{qsvLA}
					st.hw.QSVBitrateModes["h264_qsv"] = []string{qsvLA}
				}
			})
			req := transcodeRequest(t, "qsv-retry")
			// Uncalibrated 4K HDR tone-mapping on QSV admits up to 720p.
			req.Decision.MaxHeight = 720
			req.LiveInput = strings.HasPrefix(tc.name, "live")
			s := startSession(t, m, req)
			if r := get(t, s, 0); r.Code != 200 {
				t.Fatalf("%d %s", r.Code, r.Body.String())
			}
			fr.mu.Lock()
			starts := append([][]string(nil), fr.starts...)
			fr.mu.Unlock()
			if len(starts) != tc.starts {
				t.Fatalf("starts %d want %d", len(starts), tc.starts)
			}
			if enc := argValue(starts[1], "-c:v"); enc != "h264_qsv" {
				t.Fatalf("retry used %s", enc)
			}
			if hasArg(starts[1], "-look_ahead") || hasArg(starts[1], "-global_quality") != (tc.next == qsvICQ) {
				t.Fatal(starts[1])
			}
			if tc.failAll && argValue(starts[2], "-c:v") != "libx264" {
				t.Fatal(starts[2])
			}
			if m.HWAccel().QSVQualityModes["h264_qsv"][0] != tc.first {
				t.Fatal("retry mutated device capabilities")
			}
			if s.HWAccelerated() == tc.failAll {
				t.Fatal("wrong hardware status")
			}
		})
	}
}

func TestQSVParameterError(t *testing.T) {
	for _, msg := range []string{"Invalid video parameters (-15)", "Error while opening encoder", "Unsupported rate control"} {
		if !qsvParameterError(msg) {
			t.Fatal(msg)
		}
	}
	for _, msg := range []string{"", "HTTP error 403 Forbidden", "Connection timed out", "Invalid data found when processing input", "Unsupported input codec", "Error initializing an internal MFX session"} {
		if qsvParameterError(msg) {
			t.Fatal(msg)
		}
	}
}

// Ensure errors from a rejected mode are captured as probe failures, including
// stderr-only driver diagnostics, rather than silently accepting that mode.
func TestQSVProbeRejectsLookahead(t *testing.T) {
	fr := newFakeRunner()
	fr.runFunc = func(_ context.Context, cmd Command) error {
		if hasArg(cmd.Args, "-look_ahead") {
			_, _ = io.WriteString(cmd.Stderr, "invalid video parameters (-15)")
			return fmt.Errorf("exit status 1")
		}
		return errUnhandled
	}
	hw := detector(fr, "linux").detect(context.Background(), AccelQSV, "", testFeatures())
	if hw.Name != AccelQSV || hw.QSVQualityModes["h264_qsv"][0] != qsvICQ {
		t.Fatal(hw)
	}
}

func TestQSVProbeDeviceIsolation(t *testing.T) {
	fr := newFakeRunner()
	fr.runFunc = func(_ context.Context, cmd Command) error {
		if argValue(cmd.Args, "-qsv_device") == "/dev/dri/renderD129" && hasArg(cmd.Args, "-look_ahead") {
			return errors.New("unsupported rate control")
		}
		return errUnhandled
	}
	d := detector(fr, "linux")
	d.renderDevices = func() []string { return []string{"/dev/dri/renderD127", "/dev/dri/renderD128", "/dev/dri/renderD129"} }
	d.vendor = func(device string) string {
		if device == "/dev/dri/renderD127" {
			return "amd"
		}
		return "intel"
	}
	auto := d.detect(context.Background(), AccelQSV, "", testFeatures())
	if auto.Device != "/dev/dri/renderD128" {
		t.Fatal(auto)
	}
	for _, args := range fr.runCalls {
		if argValue(args, "-qsv_device") == "/dev/dri/renderD127" {
			t.Fatalf("QSV probed the AMD render node: %v", args)
		}
	}
	a := d.detect(context.Background(), AccelQSV, "/dev/dri/renderD128", testFeatures())
	b := d.detect(context.Background(), AccelQSV, "/dev/dri/renderD129", testFeatures())
	if a.QSVQualityModes["h264_qsv"][0] != qsvLA || b.QSVQualityModes["h264_qsv"][0] != qsvICQ {
		t.Fatal(a, b)
	}
}

// FFmpeg 7 and later keep QSV surfaces when -hwaccel qsv has no output
// format, and a software filter cannot take them. The software-filter route
// must decode to surfaces and download them first, as the decode probe does.
func TestQSVSoftwareFilterRouteDownloadsFrames(t *testing.T) {
	t.Run("hdr10-cpu-tonemap", func(t *testing.T) {
		info := mustParse(t, "mkv_hevc_hdr10.json")
		opts := allow()
		opts.MaxHeight = 720
		d := Decide(info, plexWeb, opts, Policy{})
		d.Kind, d.VideoCopy, d.VideoCodec, d.MaxHeight, d.ToneMap = core.DecisionTranscode, false, "h264", 720, true
		s := baseSpec(info, d)
		s.Accel = core.HWAccel{Name: AccelQSV, Device: "/dev/dri/renderD128", Encoders: []string{"h264_qsv"}}
		s.Features = qsvHDRTestFeatures(staticQSVToneMapper{})
		args := buildArgs(s)
		mustContain(t, args, "-qsv_device /dev/dri/renderD128 -hwaccel qsv -hwaccel_output_format qsv",
			"[0:0]hwdownload,format=p010le,scale=1280:720,format=yuv420p10le,tonemapx=tonemap=hable:desat=0:t=bt709:m=bt709:p=bt709:format=yuv420p,format=nv12[vout]",
			"-c:v h264_qsv")
		if n := strings.Count(joined(args), "hwdownload"); n != 1 {
			t.Fatalf("hwdownload appears %d times: %s", n, joined(args))
		}
	})
	t.Run("8bit-software-scale", func(t *testing.T) {
		info := mustParse(t, "mp4_h264_aac.json")
		opts := allow()
		opts.MaxHeight = 720
		s := baseSpec(info, Decide(info, appleTV, opts, Policy{}))
		s.Accel = core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}}
		s.Features.hwaccels = map[string]bool{"qsv": true}
		args := buildArgs(s)
		mustContain(t, args, "-hwaccel qsv -hwaccel_output_format qsv", "[0:0]hwdownload,format=nv12,scale=1280:720,format=nv12[vout]", "-c:v h264_qsv")
		mustNotContain(t, args, "vpp_qsv=", "p010le")
	})
	t.Run("unprobed-and-422-stay-on-software-decode", func(t *testing.T) {
		info := mustParse(t, "mkv_hevc_hdr10.json")
		opts := allow()
		opts.MaxHeight = 720
		d := Decide(info, plexWeb, opts, Policy{})
		d.Kind, d.VideoCopy, d.VideoCodec, d.MaxHeight, d.ToneMap = core.DecisionTranscode, false, "h264", 720, true
		hw := core.HWAccel{Name: AccelQSV, Device: "/dev/dri/renderD128", Encoders: []string{"h264_qsv"}}
		// Cold cache returns false without blocking and keeps software decode.
		block := make(chan struct{})
		fr := newFakeRunner()
		fr.runFunc = func(ctx context.Context, _ Command) error {
			select {
			case <-block:
			case <-ctx.Done():
			}
			return ctx.Err()
		}
		cache := newDecodeProbeCache(fr, "ffmpeg", "ffprobe", t.TempDir(), map[string]bool{"libx265": true})
		t.Cleanup(func() {
			close(block)
			cache.close()
		})
		s := baseSpec(info, d)
		s.Accel = hw
		s.Features = qsvHDRTestFeatures(staticQSVToneMapper{})
		s.Features.decode = cache
		args := buildArgs(s)
		mustNotContain(t, args, "-hwaccel", "hwdownload")
		mustContain(t, args, "-qsv_device /dev/dri/renderD128", "tonemapx=", "-c:v h264_qsv")

		// 4:2:2 is never admitted by decodeSample, even after probing.
		info422 := mustParse(t, "mkv_hevc_hdr10.json")
		info422.Video().PixelFormat = "yuv422p10le"
		s422 := baseSpec(info422, d)
		s422.Accel = hw
		s422.Features = qsvHDRTestFeatures(staticQSVToneMapper{})
		s422.Features.decode = cache
		args422 := buildArgs(s422)
		mustNotContain(t, args422, "-hwaccel", "hwdownload")

		// Fallback depth/pixel check when profile is absent.
		if got := hwDownloadFormat(decodeKey{codec: "hevc", depth: 10}); got != "p010le" {
			t.Fatalf("hwDownloadFormat(10-bit without profile) = %q, want p010le", got)
		}
		if got := hwDownloadFormat(decodeKey{codec: "h264", depth: 8, pixel: "yuv420p"}); got != "nv12" {
			t.Fatalf("hwDownloadFormat(8-bit) = %q, want nv12", got)
		}
	})
}

func TestQSVCalibrationCPURouteDownloadsFrames(t *testing.T) {
	for _, tc := range []struct {
		goos, want, alternate string
	}{
		{"linux", "-qsv_device /dev/dri/renderD128 -hwaccel qsv -hwaccel_output_format qsv -filter_threads ", ""},
		// The Windows D3D11 route downloads by itself; its software-decode
		// alternative must not get a download either.
		{"windows", "-hwaccel d3d11va -hwaccel_device dx -filter_threads ", "-hwaccel none -filter_threads "},
	} {
		t.Run(tc.goos, func(t *testing.T) {
			probe := main10ProbeRunner(nil)
			fr := newFakeRunner()
			fr.runFunc = func(ctx context.Context, cmd Command) error {
				if tc.goos == "windows" && argValue(cmd.Args, "-hwaccel") == "qsv" && argValue(cmd.Args, "-vf") != "" {
					return errors.New("QSV surface cannot be downloaded")
				}
				return probe.Run(ctx, cmd)
			}
			hw := core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}}
			if tc.goos == "linux" {
				hw.Device = "/dev/dri/renderD128"
			}
			cache := newDecodeProbeCache(fr, "ffmpeg", "ffprobe", t.TempDir(), map[string]bool{"libx265": true})
			t.Cleanup(cache.close)
			cache.goos = tc.goos
			cache.supports(hw, &main10DecodeSample)
			waitDecodeProbe(cache, sourceDecodeKey(hw, &main10DecodeSample))
			m := (&Manager{runner: fr, tempDir: t.TempDir()}).setTestState(hardwareState{
				hw:     hw,
				ffmpeg: "ffmpeg",
				feat:   features{filters: map[string]bool{"tonemapx": true}, decode: cache},
			})
			key := vaapiSpeedKey{vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_qsv"}, input: 2160, output: 480, fps: 24}
			if _, err := newVAAPISpeedCache(m).benchmark(context.Background(), key, "", 1); err != nil {
				t.Fatal(err)
			}
			const chain = "scale=854:480,format=yuv420p10le,tonemapx=tonemap=hable:desat=0:t=bt709:m=bt709:p=bt709:format=yuv420p,format=nv12 -an -c:v h264_qsv"
			download := ""
			if tc.goos == "linux" {
				download = "hwdownload,format=p010le,"
			}
			var cpu, alternate bool
			fr.mu.Lock()
			defer fr.mu.Unlock()
			for _, call := range fr.runCalls {
				line := strings.Join(call, " ")
				switch {
				case strings.Contains(line, tc.want):
					cpu = true
					if !strings.Contains(line, "-vf "+download+chain) {
						t.Errorf("CPU route chain: %s", line)
					}
				case tc.alternate != "" && strings.Contains(line, tc.alternate):
					alternate = true
					if !strings.Contains(line, "-vf "+chain) {
						t.Errorf("software-decode chain: %s", line)
					}
				}
			}
			if !cpu || alternate != (tc.alternate != "") {
				t.Fatalf("CPU route measured %v, alternate %v: %v", cpu, alternate, fr.runCalls)
			}
		})
	}
}
