package transcode

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// The reported Windows case: a 4K Blu-ray remux converted to 1080p on Quick
// Sync, with the decoder, vpp_qsv and the encoder in one pipeline. For every
// source shape the encoder must get the picture format it accepts (8-bit
// NV12 for H.264, P010 only for a Main10 HEVC output) from one device.
func TestQSVSourceShapesFullPipeline(t *testing.T) {
	sdr10 := func(t *testing.T) core.MediaInfo {
		info := mustParse(t, "mkv_hevc_hdr10.json")
		v := info.Video()
		v.ColorTransfer, v.ColorPrimaries, v.ColorSpace = "bt709", "bt709", "bt709"
		return info
	}
	shapes := []struct {
		name string
		info func(*testing.T) core.MediaInfo
		hdr  bool
	}{
		{"8-bit SDR", func(t *testing.T) core.MediaInfo { return mustParse(t, "mp4_h264_aac.json") }, false},
		{"10-bit SDR", sdr10, false},
		{"HDR10", func(t *testing.T) core.MediaInfo { return mustParse(t, "mkv_hevc_hdr10.json") }, true},
		{"Dolby Vision profile 8", func(t *testing.T) core.MediaInfo { return mustParse(t, "mkv_dv_p8.json") }, true},
	}
	for _, shape := range shapes {
		for _, codec := range []string{"h264", "hevc"} {
			t.Run(shape.name+"/"+codec, func(t *testing.T) {
				info := shape.info(t)
				d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerMatroska, VideoCodec: codec, MaxHeight: 1080,
					ToneMap: shape.hdr && codec == "h264", AudioCopy: true, AudioStream: -1, StripDolbyVision: info.Video().DolbyVision}
				s := baseSpec(info, d)
				s.Accel = core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv", "hevc_qsv"},
					QSVQualityModes: map[string][]string{"h264_qsv": {qsvICQ, qsvVBR}, "hevc_qsv": {qsvICQ, qsvVBR}},
					QSVBitrateModes: map[string][]string{"h264_qsv": {qsvVBR}, "hevc_qsv": {qsvVBR}}}
				s.Features = qsvHDRTestFeatures(staticQSVToneMapper{m: qsvToneMapVPP})
				s.Features.goos = "windows"
				s.Rate = rateControl{Quality: true, TargetKbps: 10000, MaxrateKbps: 12000, BufsizeKbps: 96000}
				if c, ok := contractOf(info, d); ok {
					s.Target = c
				}
				args := buildArgs(s)
				enc := codec + "_qsv"
				graph := argValue(args, "-filter_complex")
				mustContain(t, args, "-hwaccel qsv -hwaccel_output_format qsv", "-c:v "+enc, "vpp_qsv=")
				// One device: the decoder's frames carry it through vpp_qsv
				// to the encoder.
				mustNotContain(t, args, "-init_hw_device", "-filter_hw_device", "-qsv_device", "hwdownload", "hwupload")
				tenBit := planPicture(s, info.Video(), codec).tenBit
				if codec == "h264" && tenBit {
					t.Fatal("10-bit picture planned for h264_qsv")
				}
				if tenBit {
					mustContain(t, args, "format=p010le", "-profile:v main10")
				} else if !strings.Contains(graph, "format=nv12") || strings.Contains(graph, "p010") {
					t.Fatalf("8-bit encoder input not NV12: %s", graph)
				}
				if strings.Contains(graph, "tonemap=1") != (shape.hdr && codec == "h264") {
					t.Fatalf("tone map %s", graph)
				}
			})
		}
	}
}

const qsvDeviceFailedStderr = "[h264_qsv @ 00000285beed4400] Error during encoding: device failed (-17)\n" +
	"[vost#0:0/h264_qsv @ 00000285bdf66480] [enc:h264_qsv @ 00000285bf0c6780] Error submitting video frame to the encoder\n" +
	"[vost#0:0/h264_qsv @ 00000285bdf66480] [enc:h264_qsv @ 00000285bf0c6780] Error encoding a frame: I/O error\n"

func TestQSVEncodeDeviceFailedKeepsGPUForOtherStreams(t *testing.T) {
	qsv := runSpec{Accel: core.HWAccel{Name: AccelQSV}, Decision: core.Decision{VideoCodec: "h264"}, Info: mustParse(t, "mkv_hevc_hdr10.json")}
	if !looksLikeEncoderFailure(qsvDeviceFailedStderr, qsv) || !qsvEncodeFailed(qsv, qsvDeviceFailedStderr) || !skipHardwareCooldown(qsv, qsvDeviceFailedStderr) {
		t.Fatal("an encode-time MFX_ERR_DEVICE_FAILED was treated as a lost device")
	}
	m := &Manager{}
	var f hardwareFailover
	f.rejectEncoderFailure(m, qsv, []string{"-hwaccel", "qsv", "-i", "http://10.0.0.5:32450/source?token=x", "-c:v", "h264_qsv"}, qsvDeviceFailedStderr, "hardware encoder failed")
	if !f.failed[routeFor(qsv.Accel)] || len(m.hwFailed) != 0 {
		t.Fatalf("session failover=%v manager health=%v", f.failed, m.hwFailed)
	}
	if !strings.Contains(f.diag.ffmpegError, "device failed (-17)") || !strings.Contains(f.diag.ffmpegArgs, "-c:v h264_qsv") ||
		!strings.Contains(f.diag.sourceVideo, "HDR10") || strings.Contains(f.diag.ffmpegArgs, "10.0.0.5") {
		t.Fatalf("diagnostics %+v", f.diag)
	}
	// A lost device, or another backend's failure, still cools the device.
	for _, tc := range []struct {
		spec   runSpec
		stderr string
	}{
		{qsv, "[h264_qsv @ 0x1] Error during encoding: device lost (-13)\n"},
		{qsv, "[AVHWDeviceContext @ 0x1] Device creation failed: -17.\n[h264_qsv] Error during encoding: device failed (-17)\n"},
		{runSpec{Accel: core.HWAccel{Name: AccelVAAPI, Device: "/dev/dri/renderD128"}, Decision: core.Decision{VideoCodec: "h264"}}, qsvDeviceFailedStderr},
	} {
		if qsvEncodeFailed(tc.spec, tc.stderr) {
			t.Fatalf("%s treated as an encode failure: %q", tc.spec.Accel.Name, tc.stderr)
		}
		var g hardwareFailover
		m := &Manager{}
		g.rejectEncoderFailure(m, tc.spec, nil, tc.stderr, "hardware encoder failed")
		if len(m.hwFailed) != 1 {
			t.Fatalf("device fault not recorded for %q", tc.stderr)
		}
	}
}

// After -17 the session retries the next rate control on the same Intel
// device, and the manager starts later sessions there directly.
func TestSessionQSVDeviceFailedRetriesOnGPU(t *testing.T) {
	fr := newFakeRunner()
	fr.failStart = func(args []string) (string, bool) {
		if argValue(args, "-c:v") == "h264_qsv" && hasArg(args, "-look_ahead") {
			return qsvDeviceFailedStderr, true
		}
		return "", false
	}
	m := newTestManager(t, fr, config.Transcode{HWAccel: AccelQSV})
	m.editTestState(func(st *hardwareState) {
		st.hw.QSVQualityModes["h264_qsv"] = []string{qsvLA, qsvICQ, qsvVBR}
		st.hw.QSVBitrateModes["h264_qsv"] = []string{qsvLA, qsvICQ, qsvVBR}
	})
	starts := func() [][]string {
		fr.mu.Lock()
		defer fr.mu.Unlock()
		return append([][]string(nil), fr.starts...)
	}
	for i, want := range []int{2, 3} {
		req := transcodeRequest(t, "qsv-17-"+string(rune('a'+i)))
		req.Decision.MaxHeight = 720
		s := startSession(t, m, req)
		if r := get(t, s, 0); r.Code != 200 {
			t.Fatalf("%d %s", r.Code, r.Body.String())
		}
		all := starts()
		if len(all) != want {
			t.Fatalf("session %d: starts %d want %d", i, len(all), want)
		}
		last := all[len(all)-1]
		if argValue(last, "-c:v") != "h264_qsv" || hasArg(last, "-look_ahead") || !s.HWAccelerated() {
			t.Fatalf("session %d left the GPU or kept look-ahead: %s", i, joined(last))
		}
	}
	if len(m.hwFailed) != 0 || m.HWAccel().QSVQualityModes["h264_qsv"][0] != qsvLA {
		t.Fatalf("health %v modes %v", m.hwFailed, m.HWAccel().QSVQualityModes)
	}
}

// Look-ahead that passes on system memory but fails on vpp_qsv surfaces is
// kept, after the modes proven on the playback input.
func TestQSVProbeOrdersModesProvenOnGPUSurfaces(t *testing.T) {
	for _, goos := range []string{"windows", "linux"} {
		t.Run(goos, func(t *testing.T) {
			device := ""
			if goos == "linux" {
				device = "/dev/dri/renderD128"
			}
			fr := newFakeRunner()
			var surfaceProbes int
			fr.runFunc = func(_ context.Context, cmd Command) error {
				if argValue(cmd.Args, "-c:v") != "h264_qsv" {
					return errUnhandled
				}
				if strings.Contains(argValue(cmd.Args, "-vf"), "vpp_qsv=") {
					surfaceProbes++
					mustContain(t, cmd.Args, "-filter_hw_device qs", "hwupload", "-frames:v 8")
					if hasArg(cmd.Args, "-look_ahead") {
						return errors.New("device failed (-17)")
					}
				}
				return nil
			}
			f := features{encoders: map[string]bool{"h264_qsv": true}, filters: map[string]bool{"vpp_qsv": true, "hwupload": true},
				hwaccels: map[string]bool{"qsv": true}}
			hw := detector(fr, goos).detectQSV(context.Background(), device, f)
			if got := strings.Join(hw.QSVQualityModes["h264_qsv"], ","); got != "icq,vbr,la_icq" {
				t.Fatalf("quality modes %s", got)
			}
			if got := strings.Join(hw.QSVBitrateModes["h264_qsv"], ","); got != "vbr,icq,la_icq" {
				t.Fatalf("bitrate modes %s", got)
			}
			if surfaceProbes != 3 {
				t.Fatalf("surface probes %d", surfaceProbes)
			}
			// Without vpp_qsv the surface probe cannot run and says nothing.
			f.filters = map[string]bool{}
			if hw := detector(fr, goos).detectQSV(context.Background(), device, f); hw.QSVQualityModes["h264_qsv"][0] != qsvLA {
				t.Fatal(hw.QSVQualityModes)
			}
		})
	}
}

func TestFallbackDiagnosticsRedaction(t *testing.T) {
	args := []string{"-user_agent", "Ether/1", "-headers", "X-Plex-Token: abc\r\n", "-i", "https://media.example.net/v/1.mkv?api_key=s3cret",
		"-filter_complex", "[0:0]subtitles=filename='C\\:/Users/alice/sub.srt',vpp_qsv=w=1920:h=1080:format=nv12[vout]",
		"-c:v", "h264_qsv", "-segment_list", `C:\Users\alice\AppData\Ether\sessions\abc\run-1.m3u8`, "/var/lib/ether/sessions/x/%05d.mkv"}
	got := strings.Join(diagnosticArgs(args), " ")
	for _, leak := range []string{"example.net", "s3cret", "abc\r", "alice", "/var/lib", "Ether/1"} {
		if strings.Contains(got, leak) {
			t.Fatalf("%q leaked: %s", leak, got)
		}
	}
	for _, keep := range []string{"-c:v h264_qsv", "vpp_qsv=w=1920:h=1080:format=nv12", "[dir]/run-1.m3u8", "[dir]/%05d.mkv"} {
		if !strings.Contains(got, keep) {
			t.Fatalf("%q missing: %s", keep, got)
		}
	}
	stderr := redactDiagnosticText("[http @ 0x1] HTTP error 404 for http://indexer.example/get?apikey=1\nError opening output C:\\Users\\alice\\x.mkv\n[vost#0:0/h264_qsv @ 0x2] Error")
	if strings.Contains(stderr, "indexer.example") || strings.Contains(stderr, "alice") || !strings.Contains(stderr, "[vost#0:0/h264_qsv @ 0x2]") {
		t.Fatal(stderr)
	}
	facts := sourceVideoFacts(mustParse(t, "mkv_dv_p8.json").Video())
	for _, want := range []string{"hevc", "10-bit", "Dolby Vision profile 8", "x"} {
		if !strings.Contains(facts, want) {
			t.Fatalf("%q missing from %q", want, facts)
		}
	}
}
