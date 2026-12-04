package transcode

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// amfEncodeProbeArgs uses the same conservative VBR mode as playback. AMF is
// unusually driver-sensitive: advertising the encoder is not evidence that a
// particular codec/profile can open on the installed adapter.
func amfEncodeProbeArgs(enc string, main10 bool) []string {
	pixel := "yuv420p"
	profile := ""
	if main10 {
		pixel, profile = "yuv420p10le", "main10"
	}
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=24", "-frames:v", "4", "-vf", "format=" + pixel,
		"-c:v", enc, "-usage", "transcoding", "-quality", "balanced", "-rc", "vbr_peak", "-b:v", "1000k", "-maxrate", "1500k", "-bufsize", "2000k"}
	if profile != "" {
		args = append(args, "-profile:v", profile)
	}
	return append(args, "-f", "null", "-")
}

func amfFilterProbeArgs(filter, encoder string) []string {
	input := "testsrc2=size=320x240:rate=24,format=nv12"
	vf := "format=nv12,hwupload=extra_hw_frames=16," + filter
	if strings.HasPrefix(filter, "tonemap_d3d11") {
		input = "testsrc2=size=320x240:rate=24,format=p010le,setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc"
		vf = "format=p010le,hwupload=extra_hw_frames=16," + filter
	}
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-init_hw_device", "d3d11va=dx", "-filter_hw_device", "dx",
		"-f", "lavfi", "-i", input, "-frames:v", "4", "-vf", vf, "-c:v", encoder,
		"-usage", "transcoding", "-quality", "balanced", "-rc", "vbr_peak", "-b:v", "1000k", "-maxrate", "1500k", "-bufsize", "2000k", "-f", "null", "-"}
	return args
}

func amfOverlayProbeArgs(encoder string) []string {
	graph := "[0:v]format=nv12,hwupload=extra_hw_frames=16[base];" +
		"[1:v]format=bgra,hwupload=extra_hw_frames=16[sub];" +
		"[base][sub]overlay_d3d11=eof_action=pass:repeatlast=0[vout]"
	return []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-init_hw_device", "d3d11va=dx", "-filter_hw_device", "dx",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=24", "-f", "lavfi", "-i", "color=c=black@0.0:size=320x240:rate=24,format=rgba",
		"-frames:v", "4", "-filter_complex", graph, "-map", "[vout]", "-c:v", encoder,
		"-usage", "transcoding", "-quality", "balanced", "-rc", "vbr_peak", "-b:v", "1000k", "-maxrate", "1500k", "-bufsize", "2000k", "-f", "null", "-"}
}

func (d hwDetector) detectAMF(ctx context.Context, c accelCandidate, f features) core.HWAccel {
	if d.goos != "windows" || !f.hasEncoder(c.h264) || d.testRun(ctx, amfEncodeProbeArgs(c.h264, false)) != nil {
		return core.HWAccel{}
	}
	hw := core.HWAccel{Name: AccelAMF, Encoders: []string{c.h264}}
	for _, enc := range []string{c.hevc, c.av1} {
		if enc != "" && f.hasEncoder(enc) {
			if err := d.testRun(ctx, amfEncodeProbeArgs(enc, false)); err == nil {
				hw.Encoders = append(hw.Encoders, enc)
			} else {
				d.log.Debug("AMF encoder probe failed", "encoder", enc, "err", err)
			}
		}
	}
	if contains(hw.Encoders, c.hevc) && d.testRun(ctx, amfEncodeProbeArgs(c.hevc, true)) == nil {
		hw.AMFMain10 = true
	}
	for _, filter := range []string{"vpp_amf=w=160:h=120:format=nv12", "scale_d3d11=width=160:height=120:format=nv12"} {
		name := strings.SplitN(filter, "=", 2)[0]
		if f.hasFilter(name) && d.testRun(ctx, amfFilterProbeArgs(filter, c.h264)) == nil {
			hw.AMFScale = name
			break
		}
	}
	for _, filter := range []string{"bwdif_d3d11=mode=send_frame:parity=auto:deint=all", "yadif_d3d11=mode=send_frame:parity=auto:deint=all"} {
		name := strings.SplitN(filter, "=", 2)[0]
		if f.hasFilter(name) && d.testRun(ctx, amfFilterProbeArgs(filter, c.h264)) == nil {
			hw.AMFDeinterlace = name
			break
		}
	}
	if f.hasFilter("tonemap_d3d11") {
		filter := "tonemap_d3d11=tonemap=hable:format=nv12:t=bt709:m=bt709:p=bt709:r=tv"
		if d.testRun(ctx, amfFilterProbeArgs(filter, c.h264)) == nil {
			hw.AMFToneMap = "tonemap_d3d11"
		}
	}
	if f.hasFilter("overlay_d3d11") && f.overlayEOF["overlay_d3d11"] && d.testRun(ctx, amfOverlayProbeArgs(c.h264)) == nil {
		hw.AMFOverlay = "overlay_d3d11"
	}
	hw.NoGPUScale = hw.AMFScale == ""
	hw.NoGPUTonemap = hw.AMFToneMap == ""
	return hw
}

func amfScaleFilter(name string, w, h int, format string) string {
	if name == "scale_d3d11" {
		return fmt.Sprintf("scale_d3d11=width=%d:height=%d:format=%s", w, h, format)
	}
	return fmt.Sprintf("vpp_amf=w=%d:h=%d:format=%s", w, h, format)
}

func amfDeinterlaceFilter(name string) string {
	if name == "" {
		return ""
	}
	return name + "=mode=send_frame:parity=auto:deint=all"
}
