package transcode

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestVAAPIForced720pHDRFallback(t *testing.T) {
	info := core.MediaInfo{Container: "mkv", BitrateKbps: 25000, Streams: []core.StreamInfo{
		{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10,
			ColorPrimaries: "bt2020", ColorSpace: "bt2020nc", ColorTransfer: "smpte2084"},
	}}
	caps := core.ClientCaps{HDR10: true, VideoCodecs: []string{"hevc", "h264"}}
	opts := core.DecideOptions{MaxHeight: 720, MaxBitrateKbps: 4000, AudioStream: -1, SubtitleStream: -1}

	for _, tc := range []struct {
		name, main10RC, toneEncoder, codec, encoder string
		toneMap                                     bool
		kbps                                        int
	}{
		{"qualified Main10 VBR", "VBR", "hevc_vaapi", "hevc", "hevc_vaapi", false, 2400},
		{"qualified HEVC SDR", "", "hevc_vaapi", "hevc", "hevc_vaapi", true, 2400},
		{"qualified AVC SDR", "", "h264_vaapi", "h264", "h264_vaapi", true, 4000},
		{"software HDR", "", "", "hevc", "libx265", false, 2400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &hardwareState{
				hw: core.HWAccel{
					Name: AccelVAAPI, Encoders: []string{"h264_vaapi", "hevc_vaapi"},
					VAAPIBitrateRC: map[string]string{vaapiMain10: tc.main10RC},
				},
				feat: testFeatures(),
			}
			st.feat.vaapiMeasured = true
			st.feat.vaapiToneMap = func(key vaapiToneKey) vaapiToneMethod {
				if key.encoder == tc.toneEncoder {
					return vaapiToneVulkan
				}
				return ""
			}
			m := &Manager{}
			d := m.decideFor(st, info, caps, opts)
			if d.VideoCodec != tc.codec || d.ToneMap != tc.toneMap || d.MaxHeight != 720 || d.BitrateKbps != tc.kbps {
				t.Fatalf("decision = %+v", d)
			}
			spec := baseSpec(info, d)
			spec.Accel, spec.Features = st.hw, st.feat
			spec.Rate = rateControl{Quality: true, TargetKbps: tc.kbps}
			if got, _ := spec.videoEncoder(); got != tc.encoder {
				t.Fatalf("encoder = %s, want %s", got, tc.encoder)
			}
			if tc.main10RC != "" {
				mustContain(t, buildArgs(spec), "-rc_mode VBR", "-profile:v main10")
			}
			if tc.toneMap {
				plan := planVideo(spec, info.Video())
				if plan.err != nil || !hardwareToneGraph(plan) {
					t.Fatalf("expected GPU tone-map graph, got %+v", plan)
				}
			}
		})
	}
}
