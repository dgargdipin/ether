package transcode

import (
	"os"
	"path/filepath"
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
		"[hevc_qsv @ 0x1] Error during QSV decoding.: GPU Hang (-21)",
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
	saved := sysfsDRM
	sysfsDRM = t.TempDir()
	t.Cleanup(func() { sysfsDRM = saved })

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
	mustContain(t, before, "-hwaccel vaapi -hwaccel_device vaapi0 -hwaccel_output_format vaapi", "-c:v hevc_vaapi")

	m := &Manager{}
	m.guardDecode(&s, "release")
	after := buildArgs(s)
	mustNotContain(t, after, "-hwaccel ", "-hwaccel_device ", "-hwaccel_output_format ", "-skip_frame ")
	for _, args := range [][]string{before, after} {
		mustContain(t, args, "-vaapi_device /dev/dri/renderD128 -init_hw_device vulkan=vk@vaapi0 -filter_hw_device vk",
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

func TestGuardDecodeAMDVCN3UHDMain10VOD(t *testing.T) {
	root := t.TempDir()
	writeDRM := func(node, vendor, vcnMajor string) {
		dir := filepath.Join(root, node, "device")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "vendor"), []byte(vendor+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if vcnMajor != "" {
			vcnDir := filepath.Join(dir, "ip_discovery", "die", "0", "12", "0")
			if err := os.MkdirAll(vcnDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(vcnDir, "major"), []byte(vcnMajor+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	defaultNode := filepath.Base(DefaultVAAPIDevice)
	writeDRM(defaultNode, "0x1002", "3")
	writeDRM("renderD129", "0x1002", "")
	writeDRM("renderD130", "0x1002", "4")
	writeDRM("renderD131", "0x8086", "")

	saved := sysfsDRM
	sysfsDRM = root
	t.Cleanup(func() { sysfsDRM = saved })

	newSpec := func(mutate func(*runSpec)) runSpec {
		info := mustParse(t, "mkv_hevc_hdr10.json")
		s := baseSpec(info, core.Decision{
			Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "hevc", MaxHeight: 1080, ToneMap: true,
			AudioCodec: "aac", AudioStream: 1, AudioChannels: 2, AudioSampleRate: 48000, SubtitleStream: -1,
		})
		s.Protocol = core.ProtocolHLS
		s.Accel = core.HWAccel{Name: AccelVAAPI, Encoders: []string{"hevc_vaapi"}, Device: DefaultVAAPIDevice}
		s.Features.hwaccels = map[string]bool{"vaapi": true, "vulkan": true}
		s.Features.filters = map[string]bool{"scale": true, "format": true, "hwdownload": true, "hwupload": true, "scale_vaapi": true, "libplacebo": true, "trim": true, "atrim": true}
		s.Features.vaapiToneMap = func(vaapiToneKey) vaapiToneMethod { return vaapiToneVulkanVPP }
		s.Features.decode = fakeDecodeCapabilities{allow: func(core.HWAccel, *core.StreamInfo) bool { return true }}
		if mutate != nil {
			mutate(&s)
		}
		return s
	}

	tests := []struct {
		name               string
		mutate             func(*runSpec)
		wantSoftwareDecode bool
	}{
		{
			name:               "unsafe AMD VCN 3 UHD Main10 VOD at offset zero",
			wantSoftwareDecode: true,
		},
		{
			name: "unsafe AMD VCN 3 via default VAAPI device",
			mutate: func(s *runSpec) {
				s.Accel.Device = ""
			},
			wantSoftwareDecode: true,
		},
		{
			name: "unsafe AMD missing VCN major UHD Main10 VOD",
			mutate: func(s *runSpec) {
				s.Accel.Device = "/dev/dri/renderD129"
			},
			wantSoftwareDecode: true,
		},
		{
			name: "safe AMD VCN 4 UHD Main10 VOD keeps hardware decode",
			mutate: func(s *runSpec) {
				s.Accel.Device = "/dev/dri/renderD130"
			},
			wantSoftwareDecode: false,
		},
		{
			name: "non-AMD Intel VAAPI UHD Main10 VOD keeps hardware decode",
			mutate: func(s *runSpec) {
				s.Accel.Device = "/dev/dri/renderD131"
			},
			wantSoftwareDecode: false,
		},
		{
			name: "live UHD Main10 HEVC on AMD VCN 3 keeps hardware decode",
			mutate: func(s *runSpec) {
				s.LiveInput = true
			},
			wantSoftwareDecode: false,
		},
		{
			name: "live VAAPI opening with MalformedHEVC and LiveKeyframeOpening keeps hardware decode",
			mutate: func(s *runSpec) {
				s.Start = 0
				s.LiveInput = true
				s.LiveKeyframeOpening = true
				s.Info.Container = "mpegts"
				s.Info.Video().MalformedHEVC = true
			},
			wantSoftwareDecode: false,
		},
		{
			name: "live VAAPI opening with MalformedHEVC and LiveKeyframeInput keeps hardware decode",
			mutate: func(s *runSpec) {
				s.Start = 0
				s.LiveInput = true
				s.LiveKeyframeInput = true
				s.Info.Video().MalformedHEVC = true
			},
			wantSoftwareDecode: false,
		},
		{
			name: "live MalformedHEVC without VAAPI live opening uses software decode",
			mutate: func(s *runSpec) {
				s.LiveInput = true
				s.Info.Video().MalformedHEVC = true
			},
			wantSoftwareDecode: true,
		},
		{
			name: "8-bit UHD HEVC VOD on AMD VCN 3 keeps hardware decode",
			mutate: func(s *runSpec) {
				v := s.Info.Video()
				v.BitDepth = 8
				v.Profile = "Main"
				v.PixelFormat = "yuv420p"
			},
			wantSoftwareDecode: false,
		},
		{
			name: "non-UHD 1080p Main10 HEVC VOD on AMD VCN 3 keeps hardware decode",
			mutate: func(s *runSpec) {
				v := s.Info.Video()
				v.Width = 1920
				v.Height = 1080
			},
			wantSoftwareDecode: false,
		},
		{
			name: "non-HEVC H264 UHD 10-bit VOD on AMD VCN 3 keeps hardware decode",
			mutate: func(s *runSpec) {
				v := s.Info.Video()
				v.Codec = "h264"
				v.Profile = "High 10"
			},
			wantSoftwareDecode: false,
		},
		{
			name: "non-VAAPI QSV accelerator keeps hardware decode",
			mutate: func(s *runSpec) {
				s.Accel = core.HWAccel{Name: AccelQSV, Encoders: []string{"hevc_qsv"}, Device: DefaultVAAPIDevice}
			},
			wantSoftwareDecode: false,
		},
		{
			name: "non-VAAPI NVENC accelerator keeps hardware decode",
			mutate: func(s *runSpec) {
				s.Accel = core.HWAccel{Name: AccelNVENC, Encoders: []string{"hevc_nvenc"}, Device: DefaultVAAPIDevice}
			},
			wantSoftwareDecode: false,
		},
		{
			name: "non-VAAPI AMF accelerator keeps hardware decode",
			mutate: func(s *runSpec) {
				s.Accel = core.HWAccel{Name: AccelAMF, Encoders: []string{"hevc_amf"}, Device: DefaultVAAPIDevice}
			},
			wantSoftwareDecode: false,
		},
		{
			name: "non-VAAPI VideoToolbox accelerator keeps hardware decode",
			mutate: func(s *runSpec) {
				s.Accel = core.HWAccel{Name: AccelVideoToolbox, Encoders: []string{"hevc_videotoolbox"}, Device: DefaultVAAPIDevice}
			},
			wantSoftwareDecode: false,
		},
		{
			name: "non-VAAPI software accelerator leaves SoftwareDecode false",
			mutate: func(s *runSpec) {
				s.Accel = core.HWAccel{Name: AccelNone, Device: DefaultVAAPIDevice}
			},
			wantSoftwareDecode: false,
		},
		{
			name: "VideoCopy skips decode guard",
			mutate: func(s *runSpec) {
				s.Decision.VideoCopy = true
			},
			wantSoftwareDecode: false,
		},
	}

	m := &Manager{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newSpec(tc.mutate)
			m.guardDecode(&s, "")
			if s.SoftwareDecode != tc.wantSoftwareDecode {
				t.Fatalf("SoftwareDecode = %t, want %t", s.SoftwareDecode, tc.wantSoftwareDecode)
			}
		})
	}

	t.Run("FFmpeg args drop VAAPI decode and keep VAAPI encode on AMD VCN 3", func(t *testing.T) {
		s := newSpec(nil)
		mustContain(t, buildArgs(s), "-hwaccel vaapi", "-c:v hevc_vaapi")
		m.guardDecode(&s, "")
		args := buildArgs(s)
		mustNotContain(t, args, "-hwaccel ", "-hwaccel_device ", "-hwaccel_output_format ")
		mustContain(t, args, "-c:v hevc_vaapi")
	})
}
