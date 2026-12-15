package transcode

import (
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestVelaAdaptiveFloorAudioAndBandwidth(t *testing.T) {
	info := core.MediaInfo{BitrateKbps: 50000, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Width: 3840, Height: 2160, FrameRate: 24, BitrateKbps: 48000},
		{Index: 1, Type: "audio", Codec: "aac", Channels: 2, BitrateKbps: 192, Default: true},
		{Index: 2, Type: "audio", Codec: "flac", Channels: 6, SampleRate: 48000, BitrateKbps: 1500},
	}}
	caps := core.ClientCaps{Protocol: "vela", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"flac", "aac"}, Remote: true}
	copyDecision := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, VideoCodec: "h264", AudioCopy: true,
		AudioCodec: "flac", AudioStream: 2, SubtitleStream: -1, Container: ContainerFMP4}
	base, ok := VelaAdaptiveBaseAudio(info, copyDecision, caps, 0)
	if !ok || base.AudioCopy || base.AudioCodec != "aac" || base.AudioStream != 2 || base.AudioChannels != 2 || base.AudioBitrateKbps != 192 {
		t.Fatalf("remote top must convert the selected lossless track to stereo: %+v", base)
	}
	lowSource := info
	lowSource.Streams = slices.Clone(info.Streams)
	lowSource.Streams[0].Width, lowSource.Streams[0].Height = 1280, 720
	lowBase, ok := VelaAdaptiveBaseAudio(lowSource, copyDecision, caps, 0)
	if !ok || lowBase.AudioCopy || lowBase.AudioCodec != "aac" || lowBase.AudioChannels != 2 ||
		lowBase.AudioBitrateKbps != 160 {
		t.Fatalf("low base must encode audio with the rung budget: %+v", lowBase)
	}

	variants, _ := AdaptiveQualityVariants(info, base, caps, 0, 0, 0, QualitySupport{})
	for _, q := range variants {
		if q.Decision.AudioCopy || q.Decision.AudioCodec != "aac" || q.Decision.AudioStream != 2 ||
			!adaptiveTracksMatch(qualityRung(info, q), rung{decision: base}) {
			t.Fatalf("adaptive rendition did not retain the encoded track: %+v", q)
		}
	}
	for _, want := range []struct {
		height, width, video, audio, peak int
	}{{240, 426, 204, 96, 400}, {360, 640, 800, 128, 1113}, {480, 852, 1500, 160, 1992}, {720, 1280, 4000, 160, 4992}} {
		i := slices.IndexFunc(variants, func(q core.QualityVariant) bool {
			return q.StepHeight == want.height && q.Rung.VideoBitrate == want.video*1000
		})
		if i < 0 {
			t.Fatalf("missing %dp at %d kbps", want.height, want.video)
		}
		q := variants[i]
		if q.Rung.Height != want.height || q.Rung.Width != want.width || q.Decision.AudioChannels != 2 ||
			q.Decision.AudioBitrateKbps != want.audio || q.Rung.AverageBandwidth != (want.video+want.audio)*1000 ||
			q.Rung.Bandwidth != want.peak*1000 {
			t.Fatalf("unexpected %dp rendition: %+v", want.height, q)
		}
	}
	capped, _ := AdaptiveQualityVariants(info, base, caps, 0, 0, 400, QualitySupport{})
	if len(capped) != 1 || !IsVelaAdaptiveFloor(capped[0].Rung) {
		t.Fatalf("400 kbps cap should retain the 240p encode: %+v", capped)
	}
	rt := []rung{{decision: base}, qualityRung(info, capped[0])}
	if got := adaptiveEncodedTop(info, rt, 400); got != 1 {
		t.Fatalf("expected the 240p encode to replace an unverified copy clock, picked index %d", got)
	}
	fixed, _ := VelaQualityVariants(info, base, caps, 0, 0, 0, QualitySupport{})
	caps.Protocol = "emby"
	emby, _ := AdaptiveQualityVariants(info, base, caps, 0, 0, 0, QualitySupport{})
	for _, set := range [][]core.QualityVariant{fixed, emby} {
		if slices.ContainsFunc(set, func(q core.QualityVariant) bool { return IsVelaAdaptiveFloor(q.Rung) || q.AdaptiveAudio }) {
			t.Fatalf("Vela adaptive policy escaped its ladder: %+v", set)
		}
	}
}

func TestVelaAdaptiveMasterAudioFormat(t *testing.T) {
	for _, tc := range []struct {
		name, source, codec string
		codecs              []string
		remote              bool
		cap, input, output  int
		audio240, audio360  int
	}{
		{"local surround", "flac", "aac", []string{"flac", "eac3", "aac"}, false, 0, 8, 6, 160, 192},
		{"local low cap", "truehd", "aac", []string{"truehd", "aac"}, false, 3000, 6, 2, 96, 128},
		{"local high cap", "pcm_s24le", "aac", []string{"pcm_s24le", "aac"}, false, 3001, 6, 6, 160, 192},
		{"local stereo", "aac", "aac", []string{"aac"}, false, 0, 2, 2, 96, 128},
		{"local mono", "aac", "aac", []string{"aac"}, false, 0, 1, 2, 96, 128},
		{"local E-AC-3 only", "eac3", "eac3", []string{"eac3"}, false, 0, 6, 6, 224, 224},
		{"remote AC-3 only", "ac3", "ac3", []string{"ac3"}, true, 10000, 6, 2, 96, 128},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := core.MediaInfo{Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, BitrateKbps: 8000},
				{Index: 1, Type: "audio", Codec: tc.source, Channels: tc.input, SampleRate: 44100, BitrateKbps: 1500},
			}}
			caps := core.ClientCaps{Protocol: "vela", VideoCodecs: []string{"h264"}, AudioCodecs: tc.codecs, Remote: tc.remote}
			copyDecision := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, VideoCodec: "h264", AudioCopy: true,
				AudioCodec: tc.source, AudioStream: 1, SubtitleStream: -1, Container: ContainerFMP4}
			base, ok := VelaAdaptiveBaseAudio(info, copyDecision, caps, tc.cap)
			if !ok || base.AudioCopy || base.AudioCodec != tc.codec || base.AudioChannels != tc.output || base.AudioSampleRate != 48000 {
				t.Fatalf("unexpected adaptive audio plan: %+v", base)
			}
			variants, _ := AdaptiveQualityVariants(info, base, caps, 0, 0, tc.cap, QualitySupport{})
			for _, q := range variants {
				if !adaptiveTracksMatch(qualityRung(info, q), rung{decision: base}) {
					t.Fatalf("%s changed the planned audio format: %+v", q.Rung.ID, q.Decision)
				}
			}
			for height, audio := range map[int]int{240: tc.audio240, 360: tc.audio360} {
				i := slices.IndexFunc(variants, func(q core.QualityVariant) bool { return q.StepHeight == height })
				if i < 0 {
					t.Fatalf("missing %dp rendition", height)
				}
				q := variants[i]
				if q.Decision.AudioBitrateKbps != audio || q.Rung.Bandwidth != peakKbps(q.Rung.VideoBitrate/1000+audio)*1000 {
					t.Fatalf("unexpected %dp audio budget: %+v", height, q)
				}
				q.Decision.AudioChannels++
				if adaptiveTracksMatch(qualityRung(info, q), rung{decision: base}) {
					t.Fatalf("%s accepted a different channel layout", q.Rung.ID)
				}
			}
		})
	}
}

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
