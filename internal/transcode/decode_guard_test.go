package transcode

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestHardwareDecodeCorruption(t *testing.T) {
	for _, line := range []string{
		"[hevc @ 0x1] Could not find ref with POC 34",
		"[hevc @ 0x1] Error constructing the frame RPS.",
		"[hevc @ 0x1] First slice in a frame missing.",
		"[hevc @ 0x1] Skipping invalid undecodable NALU: 1",
		"[h264 @ 0x1] hardware accelerator failed to decode picture",
		"[hevc @ 0x1] Failed to sync surface 0x7",
		"[hevc @ 0x1] Failed to issue decode: 1 (operation failed)",
	} {
		guard := newDecodeCorruption()
		guard.observe("[dca @ 0x1] Error submitting packet")
		guard.observe("[hevc_vaapi @ 0x1] Failed to allocate encode surface")
		guard.observe("[hevc @ 0x1] Skipping invalid undecodable NALU: 39")
		if got := guard.trigger(); got != "" {
			t.Fatalf("unrelated stderr triggered fallback: %q", got)
		}
		guard.observe(line)
		guard.observe("[hevc @ 0x1] Could not find ref with POC 36")
		if got := guard.trigger(); got != line {
			t.Errorf("trigger = %q, want first matching line %q", got, line)
		}
	}
}

func TestUnindexedRestartKeepsVAAPIEncode(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	info.Container = "mpegts"
	info.Keyframes = []core.KeyframePoint{{Time: time.Minute, Offset: 1000}}
	s := baseSpec(info, core.Decision{
		Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "hevc", MaxHeight: 720, ToneMap: true,
		AudioCodec: "aac", AudioStream: 1, AudioChannels: 2, AudioSampleRate: 48000, SubtitleStream: -1,
	})
	s.Start, s.StartSeg = 106*time.Second, 29
	s.Protocol = core.ProtocolHLS
	s.ChunkDir, s.ChunkCut = "/tmp/sess/c-3", 500*time.Millisecond
	s.Accel = core.HWAccel{Name: AccelVAAPI, Encoders: []string{"hevc_vaapi"}, Device: "/dev/dri/renderD128"}
	s.Features.hwaccels = map[string]bool{"vaapi": true, "vulkan": true}
	s.Features.filters = map[string]bool{"scale": true, "format": true, "hwdownload": true, "hwupload": true, "scale_vaapi": true, "libplacebo": true, "trim": true, "atrim": true}
	s.Features.vaapiToneMap = func(vaapiToneKey) vaapiToneMethod { return vaapiToneVulkanVPP }
	s.Features.decode = fakeDecodeCapabilities{allow: func(core.HWAccel, *core.StreamInfo) bool { return true }}

	before := buildArgs(s)
	mustContain(t, before, "-hwaccel vaapi -hwaccel_device va -hwaccel_output_format vaapi", "-c:v hevc_vaapi")

	m := &Manager{}
	m.guardDecode(&s, "release")
	after := buildArgs(s)
	mustNotContain(t, after, "-hwaccel ", "-hwaccel_device ", "-hwaccel_output_format ", "-skip_frame ")
	for _, args := range [][]string{before, after} {
		mustContain(t, args, "-init_hw_device vaapi=va:/dev/dri/renderD128 -init_hw_device vulkan=vk@va -filter_hw_device vk",
			"-start_at_zero -copyts -noaccurate_seek -ss 104.000 -i", "libplacebo=", "-c:v hevc_vaapi")
	}
	mustContain(t, after, "format=p010le,hwupload=derive_device=vaapi,scale_vaapi=")

	s.Start, s.SoftwareDecode = 0, false
	m.guardDecode(&s, "release")
	mustContain(t, buildArgs(s), "-hwaccel vaapi")
	s.LiveInput, s.Info.Video().MalformedHEVC = true, true
	m.guardDecode(&s, "")
	mustNotContain(t, buildArgs(s), "-hwaccel ")
	mustContain(t, buildArgs(s), "-c:v hevc_vaapi")
	s.LiveKeyframeOpening, s.SoftwareDecode = true, false
	m.guardDecode(&s, "")
	mustContain(t, buildArgs(s), "-hwaccel vaapi", "-c:v hevc_vaapi")

	s.LiveInput, s.Info.Video().MalformedHEVC, s.SoftwareDecode = false, false, false
	m.softwareDecodeReleases.Store("release", struct{}{})
	m.guardDecode(&s, "release")
	mustNotContain(t, buildArgs(s), "-hwaccel ")
}
