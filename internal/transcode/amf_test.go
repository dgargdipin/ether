package transcode

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func amfTestFeatures() features {
	f := testFeatures()
	f.encoders = map[string]bool{"libx264": true, "libx265": true, "h264_amf": true, "hevc_amf": true, "av1_amf": true}
	f.hwaccels = map[string]bool{"d3d11va": true, "dxva2": true}
	f.filters = map[string]bool{
		"scale": true, "format": true, "overlay": true, "zscale": true, "tonemap": true,
		"vpp_amf": true, "scale_d3d11": true, "bwdif_d3d11": true,
		"tonemap_d3d11": true, "overlay_d3d11": true,
	}
	f.overlayEOF = map[string]bool{"overlay_d3d11": true}
	return f
}

func TestDetectAMFAndIndependentProbes(t *testing.T) {
	f := amfTestFeatures()
	fr := newFakeRunner()
	fr.failEncode = map[string]bool{}
	hw := detector(fr, "windows").detect(context.Background(), "auto", "", f)
	if hw.Name != AccelAMF || !reflect.DeepEqual(hw.Encoders, []string{"h264_amf", "hevc_amf", "av1_amf"}) {
		t.Fatalf("AMF detection = %+v", hw)
	}
	if hw.AMFScale != "vpp_amf" || hw.AMFDeinterlace != "bwdif_d3d11" || hw.AMFToneMap != "tonemap_d3d11" || hw.AMFOverlay != "overlay_d3d11" || !hw.AMFMain10 {
		t.Fatalf("AMF processing probes = %+v", hw)
	}
	joinedCalls := ""
	for _, call := range fr.runCalls {
		joinedCalls += joined(call) + "\n"
	}
	for _, want := range []string{"-c:v h264_amf", "-c:v hevc_amf", "-c:v av1_amf", "vpp_amf=", "bwdif_d3d11=", "tonemap_d3d11=", "overlay_d3d11="} {
		if !strings.Contains(joinedCalls, want) {
			t.Errorf("missing probe %q in:\n%s", want, joinedCalls)
		}
	}

	fr = newFakeRunner()
	fr.failEncode = map[string]bool{"hevc_amf": true, "filter:vpp_amf": true, "filter:bwdif_d3d11": true, "filter:overlay_d3d11": true}
	hw = detector(fr, "windows").detect(context.Background(), AccelAMF, "", f)
	if !reflect.DeepEqual(hw.Encoders, []string{"h264_amf", "av1_amf"}) || hw.AMFScale != "scale_d3d11" || hw.AMFDeinterlace != "" || hw.AMFOverlay != "" {
		t.Fatalf("independent AMF fallback = %+v", hw)
	}
}

func TestAMFEncoderAndD3D11GraphConstruction(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	opts := allow()
	opts.MaxHeight = 720
	s := baseSpec(info, Decide(info, plexWeb, opts, Policy{}))
	s.Accel = core.HWAccel{Name: AccelAMF, Encoders: []string{"h264_amf", "hevc_amf", "av1_amf"}, AMFScale: "scale_d3d11", AMFDeinterlace: "bwdif_d3d11", AMFToneMap: "tonemap_d3d11", AMFOverlay: "overlay_d3d11", AMFMain10: true}
	s.Features = amfTestFeatures()
	args := buildArgs(s)
	mustContain(t, args, "-hwaccel d3d11va -hwaccel_output_format d3d11", "tonemap_d3d11=tonemap=hable:format=nv12:t=bt709:m=bt709:p=bt709:r=tv", "scale_d3d11=width=1280:height=720:format=nv12", "-c:v h264_amf", "-usage transcoding -quality balanced -rc vbr_peak")
	mustNotContain(t, args, "zscale=", "hwdownload")

	s.Accel.AMFToneMap = ""
	args = buildArgs(s)
	mustContain(t, args, "zscale=", "-c:v h264_amf")
	mustNotContain(t, args, "tonemap_d3d11=", "-hwaccel_output_format d3d11")

	s.Decision.VideoCodec = "hevc"
	s.Decision.ToneMap = false
	args = buildArgs(s)
	mustContain(t, args, "-c:v hevc_amf", "-profile:v main10", "-header_insertion_mode gop -gops_per_idr 1")
	s.Accel.AMFMain10 = false
	mustContain(t, buildArgs(s), "-c:v libx265")

	s.Decision.VideoCodec = "av1"
	args = buildArgs(s)
	mustContain(t, args, "-c:v av1_amf", "-usage transcoding -quality balanced -rc vbr_peak", "-header_insertion_mode gop")
}

func TestAMFDecodeRoutePrefersD3D11AndRetainsDXVA2(t *testing.T) {
	info := mustParse(t, "mp4_h264_aac.json")
	v := info.Video()
	hw := core.HWAccel{Name: AccelAMF}
	c := &decodeProbeCache{results: map[decodeKey]bool{}, reasons: map[decodeKey]string{}}
	k := sourceDecodeKey(hw, v)
	c.results[k] = true
	c.reasons[k] = "hardware decode/download probe passed: dxva2"
	if got := c.route(hw, v); got != "dxva2" {
		t.Fatalf("route = %q", got)
	}
	s := baseSpec(info, core.Decision{Kind: core.DecisionTranscode, Container: ContainerMatroska, VideoCodec: "h264", MaxHeight: 720})
	s.Accel = core.HWAccel{Name: AccelAMF, Encoders: []string{"h264_amf"}, AMFScale: "scale_d3d11"}
	s.Features = amfTestFeatures()
	s.Features.decode = c
	args := buildArgs(s)
	mustContain(t, args, "-hwaccel dxva2", "-c:v h264_amf")
	mustNotContain(t, args, "scale_d3d11=", "-hwaccel_output_format d3d11")
}

func TestAMFInterlaceUsesProbedD3D11Deinterlacer(t *testing.T) {
	info := mustParse(t, "mp4_h264_aac.json")
	info.Video().Interlaced = true
	s := baseSpec(info, core.Decision{Kind: core.DecisionTranscode, Container: ContainerMatroska, VideoCodec: "h264", MaxHeight: 720})
	s.Accel = core.HWAccel{Name: AccelAMF, Encoders: []string{"h264_amf"}, AMFScale: "vpp_amf", AMFDeinterlace: "bwdif_d3d11"}
	s.Features = amfTestFeatures()
	args := buildArgs(s)
	mustContain(t, args, "bwdif_d3d11=mode=send_frame:parity=auto:deint=all", "vpp_amf=w=1280:h=720:format=nv12")
	mustNotContain(t, args, "yadif=mode=")
	s.Accel.AMFDeinterlace = ""
	mustContain(t, buildArgs(s), "yadif=mode=send_frame:parity=auto:deint=all")
}
