package transcode

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The adaptive ladder follows the base decision's range: a Vela client that
// declares no HDR (HDR10 off after its caps are built) gets a tone-mapped SDR
// ladder for a PQ source, one that declares hdr10 keeps PQ rungs, and a DV
// source keeps its HDR10 base-layer ladder for an HDR10 display.
func TestAdaptiveLadderFollowsDeclaredHDR(t *testing.T) {
	video := core.StreamInfo{Index: 0, Type: "video", Codec: "hevc", Profile: "Main 10", Width: 3840, Height: 2160, BitDepth: 10, FrameRate: 24, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", ColorSpace: "bt2020nc"}
	dv := video
	dv.DolbyVision, dv.DolbyVisionProfile = true, 8
	opts := core.DecideOptions{DirectPlay: true, DirectStream: true, Protocol: core.ProtocolHLS, AudioStream: -1, SubtitleStream: -1}
	caps := func(hdr ...string) core.ClientCaps {
		return core.ClientCaps{Protocol: "vela", Platform: "tvOS", VideoCodecs: []string{"hevc", "h264"}, AudioCodecs: []string{"aac"}, Containers: []string{"mp4"},
			HDR10: len(hdr) > 0, HDRFormats: hdr, DolbyVisionBaseOnly: true}
	}
	for _, tc := range []struct {
		name  string
		video core.StreamInfo
		caps  core.ClientCaps
		want  string
	}{
		{"pq source, no hdr declared", video, caps(), rangeSDR},
		{"pq source, hdr10 declared", video, caps("hdr10"), rangeHDR10},
		{"dv 8.1 source, hdr10 declared", dv, caps("hdr10"), rangeHDR10},
		{"dv 8.1 source, no hdr declared", dv, caps(), rangeSDR},
	} {
		info := core.MediaInfo{Container: "mpegts", Duration: time.Hour, BitrateKbps: 60000, Streams: []core.StreamInfo{tc.video, {Index: 1, Type: "audio", Codec: "aac", Channels: 2, BitrateKbps: 192}}}
		base, shared := AdaptiveAudio(info, Decide(info, tc.caps, opts, Policy{HEVCEncoder: true}), tc.caps)
		if !shared {
			t.Fatalf("%s: no shared audio: %+v", tc.name, base)
		}
		variants, limits := AdaptiveQualityVariants(info, base, tc.caps, 0, 2160, 0, QualitySupport{HEVC: true, ToneMap: true})
		if len(variants) == 0 {
			t.Fatalf("%s: no rungs (base %+v): %+v", tc.name, base, limits)
		}
		for _, q := range variants {
			if q.Rung.DynamicRange != tc.want || q.Decision.ToneMap != (tc.want == rangeSDR) {
				t.Fatalf("%s: rung %s range=%s toneMap=%v, want %s (base %q)", tc.name, q.Rung.ID, q.Rung.DynamicRange, q.Decision.ToneMap, tc.want, base.Reason)
			}
		}
	}
}

func TestVelaP8AutoAndFixedQualityFollowSinkAndEncoder(t *testing.T) {
	v := core.StreamInfo{Type: "video", Codec: "hevc", Profile: "Main 10", Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020",
		DolbyVision: true, DolbyVisionProfile: 8, DolbyVisionCompatibilityID: 1}
	info := core.MediaInfo{Container: "mkv", BitrateKbps: 65000, Streams: []core.StreamInfo{v}}
	opts := core.DecideOptions{DirectPlay: true, DirectStream: true, Protocol: core.ProtocolHLS,
		AudioStream: -1, SubtitleStream: -1, ToneMapMaxHeight: 720}
	hdr := core.ClientCaps{Protocol: "vela", VideoCodecs: []string{"hevc", "h264"}, Containers: []string{"mp4"},
		HDR10: true, HDRFormats: []string{"hdr10", "dv"}, DolbyVision: true, DVProfiles: []int{8},
		DVProfileVariants: []string{"8.1"}}
	policy := Policy{HEVCEncoder: true, HEVCHardware: true}
	got := Decide(info, hdr, opts, policy)
	if !got.VideoCopy || got.ToneMap || got.VideoCodec != "hevc" {
		t.Fatalf("HDR sink needs a 4K copy, got %+v", got)
	}
	hdr.HDR10, hdr.DolbyVision, hdr.HDRFormats = false, false, nil
	got = Decide(info, hdr, opts, policy)
	if got.VideoCopy || !got.ToneMap || got.VideoCodec != "hevc" || got.MaxHeight != 720 {
		t.Fatalf("SDR sink needs the budgeted HEVC tone-map, got %+v", got)
	}
	support := QualitySupport{HEVC: true, ToneMap: true}
	fixed, _ := VelaQualityVariants(info, got, hdr, 0, 2160, 0, support)
	if len(fixed) == 0 || fixed[0].Rung.Height != 2160 || fixed[0].Rung.Codec != "hevc" ||
		fixed[0].Rung.VideoBitrate != 24000000 || !fixed[0].Decision.ToneMap {
		t.Fatalf("fixed 4K quality did not prefer HEVC: %+v", fixed)
	}
	adaptive, _ := AdaptiveQualityVariants(info, got, hdr, 0, 2160, 0, support)
	for _, rung := range adaptive {
		if rung.Rung.Height == 1080 && rung.Rung.Codec == "hevc" && rung.Decision.ToneMap {
			return
		}
	}
	t.Fatalf("HEVC tone-map ladder skipped 1080p: %+v", adaptive)
}
