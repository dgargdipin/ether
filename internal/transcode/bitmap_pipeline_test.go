package transcode

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// These are argument-only contracts: no device or FFmpeg process is needed.
func TestBitmapHDRHardwareRoutes(t *testing.T) {
	for _, tc := range []struct {
		name, accel, mapper, scaler, frame, overlay, upload string
	}{
		{"videotoolbox", AccelVideoToolbox, "tonemap_videotoolbox", "scale_vt", "videotoolbox_vld", "overlay=eof_action=pass,format=yuv420p", ""},
		{"cuda-download", AccelNVENC, "tonemap_cuda", "scale_cuda", "cuda", "overlay=eof_action=pass,format=yuv420p", ""},
		{"cuda-overlay", AccelNVENC, "tonemap_cuda", "scale_cuda", "cuda", "overlay_cuda=eof_action=pass:repeatlast=0", ",format=yuva420p,hwupload_cuda"},
		{"vaapi-download", AccelVAAPI, "tonemap_vaapi", "scale_vaapi", "vaapi", "overlay=eof_action=pass,format=nv12,hwupload", ""},
		{"vaapi-vulkan", AccelVAAPI, "libplacebo", "scale_vaapi", "vaapi", "overlay=eof_action=pass,format=nv12,hwupload=derive_device=vaapi", ""},
		{"qsv-opencl", AccelQSV, "tonemap_opencl", "scale", "", "overlay=eof_action=pass,format=nv12", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := mustParse(t, "mkv_hevc_hdr10.json")
			for i := range info.Streams {
				if info.Streams[i].Index == 4 {
					info.Streams[i].Codec = "hdmv_pgs_subtitle"
				}
			}
			d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "h264", MaxHeight: 720, AudioStream: 1, AudioCopy: true, SubtitleStream: 4, BurnSubtitles: true, ToneMap: true}
			s := baseSpec(info, d)
			s.Accel = core.HWAccel{Name: tc.accel, Encoders: []string{"h264_" + tc.accel}}
			s.Features.hwaccels = map[string]bool{"videotoolbox": true, "cuda": true, "qsv": true, "vaapi": true}
			s.Features.filters = map[string]bool{"scale": true, "format": true, "overlay": true, "hwdownload": true, "hwupload": true, "hwupload_cuda": true, "tonemapx": true, tc.mapper: true, tc.scaler: true}
			if tc.accel == AccelVAAPI {
				s.Features.vaapiToneMap = func(vaapiToneKey) vaapiToneMethod {
					if !s.Features.filters[tc.mapper] {
						return ""
					}
					if tc.mapper == "libplacebo" {
						return vaapiToneVulkanVPP
					}
					return vaapiToneVPP
				}
			}
			if tc.accel == AccelQSV {
				s.Features.hwaccels["opencl"] = true
				s.Features.openCL = &openCLProbe{check: func() bool { return true }}
			}
			if strings.Contains(tc.name, "-overlay") {
				s.Features.filters[strings.Split(tc.overlay, "=")[0]] = true
			}
			args := buildArgs(s)
			graph := filterGraph(args)
			if tc.mapper == "libplacebo" {
				mustContain(t, args, "-init_hw_device vulkan=vk@vaapi0 -filter_hw_device vk", "color_primaries=bt709:color_trc=bt709:colorspace=bt709:range=tv")
			} else {
				mustContain(t, args, "t=bt709:m=bt709:p=bt709")
			}
			mustContain(t, args, tc.mapper+"=", "[0:4]scale=1280:720"+tc.upload+"[sub]", "[base][sub]"+tc.overlay+"[vout]", "-c:v h264_"+tc.accel)
			mustNotContain(t, args, "tonemapx=", "scale=3840:2160")
			if tc.frame != "" {
				mustContain(t, args, "-hwaccel_output_format "+tc.frame, tc.scaler+"=w=1280:h=720")
			}
			if tc.upload != "" {
				mustNotContain(t, args, "hwdownload")
				if tc.accel == AccelNVENC {
					mustContain(t, args, "scale_cuda=w=1280:h=720:format=yuv420p")
				}
			} else if tc.frame != "" {
				if strings.Index(graph, tc.scaler+"=") > strings.Index(graph, "hwdownload") {
					t.Fatalf("download before resize: %s", graph)
				}
			} else {
				mustContain(t, args,
					"-init_hw_device opencl=ocl -filter_hw_device ocl -hwaccel qsv -hwaccel_output_format qsv",
					"[0:0]hwdownload,format=p010le,hwupload,tonemap_opencl=")
			}
			// Seeked Matroska runs keep the existing symmetric timestamp reset;
			// the subtitle reset must occur before its hardware upload.
			s.Decision.Container = ContainerMatroska
			mustContain(t, buildArgs(s), "setpts=PTS-STARTPTS[base]", "[0:4]setpts=PTS-STARTPTS,scale=1280:720"+tc.upload+"[sub]")
			s.Decision.Container = ContainerFMP4
			delete(s.Features.filters, tc.mapper)
			mustContain(t, buildArgs(s), "tonemapx=tonemap=hable")
			mustNotContain(t, buildArgs(s), tc.mapper+"=")
			if tc.accel == AccelQSV {
				// Software filters receive downloaded QSV frames.
				mustContain(t, buildArgs(s), "-hwaccel qsv -hwaccel_output_format qsv", "[0:0]hwdownload,format=p010le,")
			} else {
				mustNotContain(t, buildArgs(s), "-hwaccel_output_format")
			}
			// RPU reshaping stays on the validated CPU path, even if all hardware
			// filters exist.
			s.Features.filters[tc.mapper] = true
			info.Video().DolbyVision, info.Video().DolbyVisionProfile = true, 5
			s.Info = info
			mustContain(t, buildArgs(s), "tonemapx=", "apply_dovi=1")
			mustNotContain(t, buildArgs(s), tc.mapper+"=")
		})
	}
}

func TestQSVBitmapHDRDownloadRoutes(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	for i := range info.Streams {
		if info.Streams[i].Index == 4 {
			info.Streams[i].Codec = "hdmv_pgs_subtitle"
		}
	}
	d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "h264", MaxHeight: 720, AudioStream: 1, AudioCopy: true, SubtitleStream: 4, BurnSubtitles: true, ToneMap: true}

	t.Run("opencl-fallback-linux-device", func(t *testing.T) {
		s := baseSpec(info, d)
		s.Accel = core.HWAccel{Name: AccelQSV, Device: "/dev/dri/renderD129", Encoders: []string{"h264_qsv"}}
		s.Features.hwaccels = map[string]bool{"qsv": true, "opencl": true}
		s.Features.openCL = &openCLProbe{check: func() bool { return true }}
		s.Features.filters = map[string]bool{"scale": true, "format": true, "overlay": true, "hwdownload": true, "hwupload": true, "tonemap_opencl": true}
		args := buildArgs(s)
		mustContain(t, args,
			"-qsv_device /dev/dri/renderD129 -init_hw_device opencl=ocl -filter_hw_device ocl -hwaccel qsv -hwaccel_output_format qsv",
			"[0:0]hwdownload,format=p010le,hwupload,tonemap_opencl=")
	})

	t.Run("opencl-fallback-windows-d3d11va", func(t *testing.T) {
		s := baseSpec(info, d)
		s.Accel = core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}}
		s.Features.hwaccels = map[string]bool{"qsv": true, "opencl": true}
		s.Features.openCL = &openCLProbe{check: func() bool { return true }}
		s.Features.filters = map[string]bool{"scale": true, "format": true, "overlay": true, "hwdownload": true, "hwupload": true, "tonemap_opencl": true}
		cache := &decodeProbeCache{
			results: map[decodeKey]bool{sourceDecodeKey(s.Accel, info.Video()): true},
			reasons: map[decodeKey]string{sourceDecodeKey(s.Accel, info.Video()): "hardware decode/download probe passed: d3d11va"},
		}
		s.Features.decode = cache
		args := buildArgs(s)
		mustContain(t, args,
			"-init_hw_device opencl=ocl -filter_hw_device ocl -init_hw_device "+intelD3D11Device+" -hwaccel d3d11va -hwaccel_device dx",
			"[0:0]format=p010le,hwupload,tonemap_opencl=")
		mustNotContain(t, args, "-hwaccel qsv", "-hwaccel_output_format", "[0:0]hwdownload")
	})

	t.Run("opencl-fallback-software-decode", func(t *testing.T) {
		s := baseSpec(info, d)
		s.SoftwareDecode = true
		s.Accel = core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}}
		s.Features.hwaccels = map[string]bool{"qsv": true, "opencl": true}
		s.Features.openCL = &openCLProbe{check: func() bool { return true }}
		s.Features.filters = map[string]bool{"scale": true, "format": true, "overlay": true, "hwdownload": true, "hwupload": true, "tonemap_opencl": true}
		args := buildArgs(s)
		mustContain(t, args,
			"-init_hw_device opencl=ocl -filter_hw_device ocl",
			"[0:0]format=p010le,hwupload,tonemap_opencl=")
		mustNotContain(t, args, "-hwaccel", "-hwaccel_output_format", "[0:0]hwdownload")
	})

	t.Run("windows-d3d11-tonemap-no-double-download", func(t *testing.T) {
		s := baseSpec(info, d)
		s.Accel = core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}, BitmapOverlay: "overlay_qsv"}
		s.Features = qsvHDRTestFeatures(staticQSVToneMapper{m: qsvToneMapD3D11})
		s.Features.filters["overlay"] = true
		s.Features.filters["hwdownload"] = true
		args := buildArgs(s)
		mustContain(t, args,
			"-hwaccel d3d11va -hwaccel_device dx -hwaccel_output_format d3d11",
			"tonemap_d3d11=",
			"hwdownload,format=nv12[base]",
			"[base][sub]overlay=eof_action=pass,format=nv12[vout]")
		mustNotContain(t, args, "overlay_qsv")
		if n := strings.Count(joined(args), "hwdownload"); n != 1 {
			t.Fatalf("hwdownload appears %d times: %s", n, joined(args))
		}
	})
}

func TestBitmapBurnCroppedCanvas(t *testing.T) {
	info := mustParse(t, "mkv_pgs.json")
	d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerMatroska, VideoCodec: "h264", MaxHeight: 720, AudioStream: 1, AudioCopy: true, SubtitleStream: 2, BurnSubtitles: true}
	s := baseSpec(info, d)
	s.PictureCrop = &pictureCrop{width: 1600, height: 800, x: 160, y: 0}
	args := buildArgs(s)
	mustContain(t, args, "crop=1600:800:160:0,scale=1728:720", "[0:2]setpts=PTS-STARTPTS,crop=iw*1600/1920:ih*800/800:iw*160/1920:ih*0/800:exact=1,scale=1728:720[sub]")
	mustNotContain(t, args, "scale=1920:800")
}

func TestNonNVIDIABitmapHardwareOverlays(t *testing.T) {
	for _, tc := range []struct {
		name, accel, overlay, upload string
		vulkan                       bool
	}{
		{"vaapi", AccelVAAPI, "overlay_vaapi=eof_action=pass:repeatlast=0", "format=bgra,hwupload=derive_device=vaapi", false},
		{"vaapi-vulkan", AccelVAAPI, "overlay_vulkan=eof_action=pass:repeatlast=0", "format=bgra,hwupload=derive_device=vulkan", true},
		{"qsv", AccelQSV, "overlay_qsv=eof_action=pass:repeatlast=0", "format=bgra,hwupload=derive_device=qsv:extra_hw_frames=64", false},
		{"amf", AccelAMF, "overlay_d3d11=eof_action=pass:repeatlast=0", "format=bgra,hwupload=derive_device=d3d11va:extra_hw_frames=16", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := mustParse(t, "mkv_pgs.json")
			d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerMatroska, VideoCodec: "h264", MaxHeight: 720, AudioStream: 1, AudioCopy: true, SubtitleStream: 2, BurnSubtitles: true}
			s := baseSpec(info, d)
			s.Accel = core.HWAccel{Name: tc.accel, Encoders: []string{"h264_" + tc.accel}, AMFScale: "scale_d3d11", AMFOverlay: "overlay_d3d11"}
			if tc.accel == AccelVAAPI || tc.accel == AccelQSV {
				s.Accel.BitmapOverlay = strings.Split(tc.overlay, "=")[0]
			}
			s.Features.hwaccels = map[string]bool{"vaapi": true, "qsv": true, "d3d11va": true, "vulkan": tc.vulkan}
			s.Features.filters = map[string]bool{"scale": true, "format": true, "overlay": true, "scale_vaapi": true, "vpp_qsv": true, "scale_d3d11": true, "hwmap": tc.vulkan}
			s.Features.overlayEOF = map[string]bool{"overlay_vaapi": !tc.vulkan, "overlay_qsv": true, "overlay_d3d11": true, "overlay_vulkan": tc.vulkan}
			args := buildArgs(s)
			mustContain(t, args, tc.overlay, tc.upload, "[0:2]setpts=PTS-STARTPTS,scale=1728:720")
			mustNotContain(t, args, "[base][sub]overlay=eof_action=pass")
			if tc.vulkan {
				mustContain(t, args, "-init_hw_device vulkan=vk@vaapi0", "hwmap=derive_device=vulkan", "hwmap=derive_device=vaapi")
				mustNotContain(t, args, "-filter_hw_device va")
			}

			// Missing EOF controls deny the hardware overlay but retain the cue.
			s.Features.overlayEOF = map[string]bool{}
			s.Accel.BitmapOverlay = ""
			if tc.accel == AccelAMF {
				s.Accel.AMFOverlay = ""
			}
			fallback := buildArgs(s)
			mustContain(t, fallback, "[base][sub]overlay=eof_action=pass")
			mustNotContain(t, fallback, tc.overlay)
		})
	}
}
