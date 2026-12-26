package transcode

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestLiveSlowHardwareDecoderLatchesCPUForItsGrant(t *testing.T) {
	state := &LiveDecodeState{}
	d := &liveHardwareDecoder{manager: &Manager{}, request: DecoderRequest{LiveDecode: state}}
	d.current.Store(&continuousDecoder{})
	if requested, _ := d.RetrySlowLiveVideo(); requested || state.FallbackReason() != "" {
		t.Fatal("a CPU decoder requested another CPU decoder")
	}
	d.current.Store(&continuousDecoder{hardwareFault: make(chan struct{})})
	if requested, _ := d.RetrySlowLiveVideo(); !requested || state.FallbackReason() == "" {
		t.Fatal("a slow hardware decoder did not select CPU for the grant")
	}
	if requested, _ := d.RetrySlowLiveVideo(); requested {
		t.Fatal("the same grant requested a second CPU replacement")
	}
}

func TestLiveSlowHardwareDecoderRemembersSourceFormat(t *testing.T) {
	manager := &Manager{}
	hw := &hardwareState{hw: core.HWAccel{Name: AccelQSV, Device: "gpu0"}}
	video := core.StreamInfo{Codec: "mpeg2video", Width: 1920, Height: 1080, FieldOrder: "tt"}
	request := DecoderRequest{InputVideo: &video, LiveDecode: &LiveDecodeState{}}
	d := &liveHardwareDecoder{manager: manager, request: request}
	d.current.Store(&continuousDecoder{hardwareFault: make(chan struct{}), liveSpeedKey: liveSpeedKey(hw, request)})
	if requested, _ := d.RetrySlowLiveVideo(); !requested {
		t.Fatal("expected a slow hardware report")
	}
	retune := request
	retune.LiveDecode = &LiveDecodeState{}
	if !manager.liveDecodeSpeeds.wasSlow(liveSpeedKey(hw, retune)) {
		t.Fatal("a new grant lost the previous hardware speed decision")
	}
	for _, other := range []core.StreamInfo{
		{Codec: "h264", Width: 1920, Height: 1080, FieldOrder: "tt"},
		{Codec: "mpeg2video", Width: 1280, Height: 720, FieldOrder: "tt"},
		{Codec: "mpeg2video", Width: 1920, Height: 1080, FieldOrder: "progressive"},
		{Codec: "mpeg2video", Width: 1920, Height: 1080, FieldOrder: "unknown"},
	} {
		retune.InputVideo = &other
		if manager.liveDecodeSpeeds.wasSlow(liveSpeedKey(hw, retune)) {
			t.Fatalf("a different source format inherited the fallback: %+v", other)
		}
	}
	retune.InputVideo = &video
	otherGPU := &hardwareState{hw: core.HWAccel{Name: AccelQSV, Device: "gpu1"}}
	if manager.liveDecodeSpeeds.wasSlow(liveSpeedKey(otherGPU, retune)) {
		t.Fatal("another GPU inherited the fallback")
	}
}

func TestLiveSlowHardwareDecoderRemembersInputWithUnknownScan(t *testing.T) {
	manager := &Manager{}
	hw := &hardwareState{hw: core.HWAccel{Name: AccelVAAPI, Device: "gpu0"}}
	video := core.StreamInfo{Codec: "h264", Width: 1920, Height: 1080}
	request := DecoderRequest{SessionID: "broadcast-channel-admit-first", InputVideo: &video, LiveInputKey: "station-input", LiveDecode: &LiveDecodeState{}}
	d := &liveHardwareDecoder{manager: manager, request: request}
	d.current.Store(&continuousDecoder{hardwareFault: make(chan struct{}), liveSpeedKey: liveSpeedKey(hw, request)})
	if requested, trial := d.RetrySlowLiveVideo(); !requested || trial {
		t.Fatal("slow hardware should request CPU decoding")
	}
	retune := request
	retune.SessionID = "broadcast-channel-admit-second"
	retune.LiveDecode = &LiveDecodeState{}
	key := liveSpeedKey(hw, retune)
	if !manager.liveDecodeSpeeds.wasSlow(key) {
		t.Fatal("a new grant for the same input lost the decision")
	}
	smaller, interlaced := video, video
	smaller.Height = 720
	interlaced.FieldOrder = "tt"
	for _, tc := range []struct {
		name, input string
		video       *core.StreamInfo
	}{
		{"backup input", "backup-input", &video},
		{"missing input key", "", &video},
		{"changed dimensions", retune.LiveInputKey, &smaller},
		{"known scan type", retune.LiveInputKey, &interlaced},
	} {
		different := retune
		different.LiveInputKey, different.InputVideo = tc.input, tc.video
		if manager.liveDecodeSpeeds.wasSlow(liveSpeedKey(hw, different)) {
			t.Errorf("%s reused the decision", tc.name)
		}
	}
}

func TestLiveFramePTSUsesExactTicks(t *testing.T) {
	const log = "[Parsed_showinfo_4 @ 0x1] n:  10 pts: 2500001 pts_time:100000"
	got, ok := liveFramePTS(log, 1, 25)
	if want := 100000*time.Second + 40*time.Millisecond; !ok || got != want {
		t.Fatalf("source timestamp = %v (%v), want %v", got, ok, want)
	}
}

func TestLiveDecoderInputArgsSetsHLSFormatBeforeLiveStartIndex(t *testing.T) {
	u, err := url.Parse("http://127.0.0.1:8080/relay/stream")
	if err != nil {
		t.Fatal(err)
	}
	args := liveDecoderInputArgs(DecoderRequest{InputFormat: "hls"}, u)
	idx := slices.Index(args, "-live_start_index")
	if idx < 2 || args[idx-2] != "-f" || args[idx-1] != "hls" {
		t.Fatalf("expected -f hls immediately before -live_start_index, got %v", args)
	}
	rw := slices.Index(args, "-rw_timeout")
	if rw < 0 || rw+1 >= len(args) || args[rw+1] != "5000000" {
		t.Fatalf("expected 5s rw_timeout for HLS, got %v", args)
	}

	tsArgs := liveDecoderInputArgs(DecoderRequest{InputFormat: "mpegts"}, u)
	tsRW := slices.Index(tsArgs, "-rw_timeout")
	if tsRW < 0 || tsRW+1 >= len(tsArgs) || tsArgs[tsRW+1] != "30000000" {
		t.Fatalf("expected 30s rw_timeout for tapped MPEG-TS loopback stream, got %v", tsArgs)
	}
}

func TestLiveHardwareDecoderArgs(t *testing.T) {
	feat := features{
		hwaccels: map[string]bool{"qsv": true, "vaapi": true, "cuda": true, "videotoolbox": true, "d3d11va": true, "dxva2": true},
		filters: map[string]bool{"hwdownload": true, "vpp_qsv": true, "deinterlace_vaapi": true, "scale_vaapi": true, "pad_vaapi": true,
			"bwdif_cuda": true, "scale_cuda": true, "pad_cuda": true, "bwdif_videotoolbox": true, "scale_vt": true, "bwdif_d3d11": true, "scale_d3d11": true},
		scaleVTFormat: true,
	}
	for _, tc := range []struct {
		name, route, surface, scale, deinterlace, pad string
	}{
		{AccelQSV, "qsv", "qsv", "vpp_qsv=w=", ":deinterlace=advanced:rate=field", ",pad="},
		{AccelVAAPI, "vaapi", "vaapi", "scale_vaapi=w=", "deinterlace_vaapi=mode=motion_adaptive:rate=field:auto=1", ",pad="},
		{AccelNVENC, "cuda", "cuda", "scale_cuda=w=", "bwdif_cuda=mode=send_field:deint=interlaced", ",pad_cuda="},
		{AccelVideoToolbox, "videotoolbox", "videotoolbox_vld", "scale_vt=w=", "bwdif_videotoolbox=mode=send_field:deint=interlaced", ",pad="},
		{AccelAMF, "d3d11va", "d3d11", "scale_d3d11=width=", "bwdif_d3d11=mode=send_field:deint=interlaced", ",pad="},
		{AccelQSV, "d3d11va", "d3d11", ",scale=w=", liveCPUDeinterlace, ",pad="},
		{AccelAMF, "dxva2", "dxva2_vld", ",scale=w=", liveCPUDeinterlace, ",pad="},
	} {
		t.Run(tc.name+"/"+tc.route, func(t *testing.T) {
			hw := core.HWAccel{Name: tc.name, AMFDeinterlace: "bwdif_d3d11"}
			if tc.name == AccelQSV || tc.name == AccelVAAPI {
				hw.Device = DefaultVAAPIDevice
			}
			interlaced, progressive := true, false
			for _, scan := range []struct {
				name       string
				video      *core.StreamInfo
				interlaced bool
			}{
				{"no probe", nil, false},
				{"empty field order", &core.StreamInfo{}, false},
				{"unknown field order", &core.StreamInfo{FieldOrder: "unknown"}, false},
				{"only legacy flag", &core.StreamInfo{Interlaced: true}, false},
				{"progressive", &core.StreamInfo{FieldOrder: "progressive", ProbedInterlaced: &progressive}, false},
				{"probed interlaced", &core.StreamInfo{ProbedInterlaced: &interlaced}, true},
				{"tt", &core.StreamInfo{FieldOrder: "tt"}, true},
				{"bb", &core.StreamInfo{FieldOrder: "bb"}, true},
				{"tb", &core.StreamInfo{FieldOrder: "tb"}, true},
				{"bt", &core.StreamInfo{FieldOrder: "bt"}, true},
			} {
				t.Run(scan.name, func(t *testing.T) {
					f := RawFormat{Width: 1920, Height: 1080, FPSNum: 25, FPSDen: 1}
					if scan.interlaced {
						f.Width, f.Height, f.FPSNum = 1280, 720, 50
					}
					r := DecoderRequest{Live: true, InputURL: "http://127.0.0.1:8080/relay/stream", InputFormat: "mpegts", Format: f, InputVideo: scan.video}
					u, err := url.Parse(r.InputURL)
					if err != nil {
						t.Fatal(err)
					}
					m := (&Manager{}).setTestState(hardwareState{hw: hw, feat: feat})
					graph := liveHardwareGraph(hw, feat, r, tc.route)
					args := m.continuousDecoderArgs(r, u, graph, "tcp://127.0.0.1:19001", "tcp://127.0.0.1:19002")
					joined := strings.Join(args, " ")
					vf := args[slices.Index(args, "-vf")+1]
					for _, arg := range []string{tc.scale, tc.pad, "hwdownload,format=nv12", "fps=" + strconv.Itoa(f.FPSNum) + "/1,", "showinfo=checksum=0", "setpts=N*", "max(2,2*trunc("} {
						if !strings.Contains(vf, arg) {
							t.Errorf("filter graph missing %q: %s", arg, vf)
						}
					}
					if tc.route == AccelVAAPI && (!strings.Contains(vf, ":out_range=tv") || !strings.Contains(vf, "hwdownload,format=nv12,setsar=1,pad=") ||
						!strings.Contains(vf, ":(ow-iw)/2:(oh-ih)/2:color=black") || strings.Contains(vf, "pad_vaapi=")) {
						t.Errorf("VAAPI should pad with black after downloading: %s", vf)
					}
					if strings.Count(vf, "hwdownload") != 1 || strings.Contains(vf, tc.deinterlace) != scan.interlaced {
						t.Errorf("wrong field processing or transfers for interlaced=%t: %s", scan.interlaced, vf)
					}
					if tc.route == "cuda" && strings.Contains(vf, ":passthrough=0") {
						t.Errorf("CUDA scaler must allow matching frames to pass through: %s", vf)
					}
					for _, arg := range []string{"-hwaccel " + tc.route + " -hwaccel_output_format " + tc.surface, "-pix_fmt yuv420p -c:v rawvideo -threads:v 1 -fps_mode passthrough", "aresample=48000:async=1,asettb=1/48000,ashowinfo"} {
						if !strings.Contains(joined, arg) {
							t.Errorf("expected %q in %s", arg, joined)
						}
					}
					fallback := liveHardwareGraph(hw, features{}, r, tc.route)
					if len(fallback.input) != 0 || !strings.Contains(liveDecoderVideoFilter(f, fallback), liveCPUDeinterlace+",scale=") {
						t.Fatalf("missing capabilities must select the original CPU decoder graph: %+v", fallback)
					}
				})
			}
		})
	}
}
