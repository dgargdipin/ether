package plex

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// A 1080p bound on H.264 must not shrink HEVC or AV1 that the same target carries.
func TestH264LimitKeepsHEVCPicture(t *testing.T) {
	const target = "add-transcode-target(type=videoProfile&context=all&protocol=hls&container=mkv&videoCodec=h264,hevc&audioCodec=aac,ac3,eac3)"
	const targetAV1 = "add-transcode-target(type=videoProfile&context=all&protocol=hls&container=mkv&videoCodec=h264,hevc,av1&audioCodec=aac,ac3,eac3)"
	const h264Only = "add-transcode-target(type=videoProfile&context=all&protocol=hls&container=mkv&videoCodec=h264&audioCodec=aac,ac3,eac3&replace=true)"
	limit := func(codec string) string {
		return "+add-limitation(scope=videoTranscodeTarget&scopeName=" + codec + "&context=streaming&protocol=hls&type=upperBound&name=video.width&value=1920)"
	}
	hevc := core.StreamInfo{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 1600, BitDepth: 10, Profile: "Main 10", Level: 150, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020"}
	dv8 := hevc
	dv8.DolbyVision, dv8.DolbyVisionProfile, dv8.DolbyVisionCompatibilityID = true, 8, 1
	av1 := core.StreamInfo{Index: 0, Type: "video", Codec: "av1", Width: 3840, Height: 1600, BitDepth: 10, Profile: "Main", ColorTransfer: "smpte2084", ColorPrimaries: "bt2020"}
	h264 := core.StreamInfo{Index: 0, Type: "video", Codec: "h264", Width: 3840, Height: 1600, BitDepth: 8, Profile: "High", Level: 51}

	atv := Request{Product: "Plex for Apple TV", Platform: "tvOS", Device: "Apple TV", Model: "AppleTV11,1"}
	ios := Request{Product: "Plex for iOS", Platform: "iOS", Device: "iPhone", Model: "17,1"}
	for _, c := range []struct {
		name   string
		client Request
		extra  string
		mde    bool
		video  core.StreamInfo
		copied bool
	}{
		{"Apple TV Dolby Vision 8", atv, target, false, dv8, true},
		{"Apple TV HDR10", atv, target, false, hevc, true},
		{"iOS Dolby Vision 8", ios, target, false, dv8, true},
		{"Apple TV AV1 under H264 limit", atv, targetAV1 + limit("h264"), true, av1, true},
		{"Apple TV declared H264 limit", atv, target + limit("h264"), true, dv8, true},
		{"declared limit on both codecs", atv, target + limit("h264,hevc"), true, dv8, false},
		{"declared limit on every codec", atv, target + limit("*"), true, dv8, false},
		{"H264 source above its limit", atv, target, false, h264, false},
		{"target carries only H264", atv, h264Only, false, dv8, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			f.playback.info = core.MediaInfo{Container: "mkv", Duration: 2 * time.Hour, BitrateKbps: 25000, Streams: []core.StreamInfo{
				c.video, {Index: 1, Type: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000, BitrateKbps: 768},
			}}
			f.srv.setTranscoder(&samsungRealDecider{f.trans})
			pr := c.client
			pr.User, pr.ClientID, pr.ProfileExtra = &ownerUser, "codec-limits", c.extra
			p := playRequest{key: fightClub.Key, caps: pr.ClientCaps(0), sessionID: "codec-limits", protocol: core.ProtocolHLS, mde: c.mde, audioSel: -1, subSel: -1,
				opts: core.DecideOptions{DirectStream: true, AudioStream: -1, SubtitleStream: -1, Protocol: core.ProtocolHLS}}
			_, _, d, err := f.srv.prepare(context.Background(), &pr, &p)
			if err != nil {
				t.Fatal(err)
			}
			if d.VideoCopy != c.copied {
				t.Fatalf("video copied = %v, want %v: %s", d.VideoCopy, c.copied, d.Reason)
			}
			// 3840x1600 fitted to the 1920 bound is 800 lines.
			if !c.copied && (d.VideoCodec != "h264" || d.MaxHeight != 800) {
				t.Fatalf("encoded %s %dp, want h264 800p: %s", d.VideoCodec, d.MaxHeight, d.Reason)
			}
			if c.copied && strings.Contains(d.Reason, "exceeds") {
				t.Fatalf("H264 bound reported against copied %s: %s", c.video.Codec, d.Reason)
			}
		})
	}
}

func TestLimitTargetHeight(t *testing.T) {
	for _, c := range []struct {
		name, codecs, target string
		decoderOnly          bool
		height               int
		codecHeights         map[string]int
	}{
		{"one of two codecs", "h264", "h264,hevc", false, 0, map[string]int{"h264": 1080}},
		{"codec alias", "avc1", "h264,hevc", false, 0, map[string]int{"h264": 1080}},
		{"h265 alias in both lists", "h265,vp9", "h264,mpeg4,h265", false, 0, map[string]int{"hevc": 1080}},
		{"h265 limit on hevc target", "h265", "h264,hevc", false, 0, map[string]int{"hevc": 1080}},
		{"av01 alias on av1 target", "av01.0.08M.10", "h264,av1", false, 0, map[string]int{"av1": 1080}},
		{"only codec", "h264", "h264", false, 1080, nil},
		{"both codecs", "hevc,h264", "h264,hevc", false, 1080, nil},
		{"every codec", "*", "h264,hevc", false, 1080, nil},
		{"every codec with decoderOnly", "*", "h264,hevc", true, 1080, nil},
		{"every codec on empty target", "*", "", false, 1080, nil},
		{"specific codec on empty target", "h264", "", false, 0, nil},
		{"unrestricted target", "h264", "*", false, 0, map[string]int{"h264": 1080}},
		{"codec outside the target", "av1,h264", "h264,hevc", false, 0, map[string]int{"h264": 1080}},
		{"Android TV decoder", "h264", "h264", true, 0, map[string]int{"h264": 1080}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var caps core.ClientCaps
			limitTargetHeight(&caps, c.codecs, c.target, 1080, c.decoderOnly, "test")
			if caps.MaxHeight != c.height || caps.ExplicitMaxHeight != (c.height > 0) || !maps.Equal(caps.VideoMaxHeights, c.codecHeights) {
				t.Fatalf("got height %d explicit %v codecs %v, want %d %v", caps.MaxHeight, caps.ExplicitMaxHeight, caps.VideoMaxHeights, c.height, c.codecHeights)
			}
		})
	}
}

func TestLimitTargetLevel(t *testing.T) {
	for _, c := range []struct {
		name, codecs, target string
		level                int
		decoderOnly          bool
		androidMobile        bool
		wantHeight           int
		wantLevels           map[string]int
		wantCodecHeights     map[string]int
	}{
		{
			name:   "h264 level on multi-codec target stays scoped",
			codecs: "h264", target: "h264,hevc", level: 41,
			wantLevels:       map[string]int{"h264": 41},
			wantCodecHeights: map[string]int{"h264": 1080},
		},
		{
			name:   "avc1 alias matches h264",
			codecs: "avc1", target: "h264,hevc", level: 40,
			wantLevels:       map[string]int{"h264": 40},
			wantCodecHeights: map[string]int{"h264": 1080},
		},
		{
			name:   "hevc level records level and height",
			codecs: "hevc", target: "h264,hevc", level: 123,
			wantLevels:       map[string]int{"hevc": 123},
			wantCodecHeights: map[string]int{"hevc": 1080},
		},
		{
			name:   "h265 alias records hevc level and height",
			codecs: "h265", target: "h264,h265", level: 153,
			wantLevels:       map[string]int{"hevc": 153},
			wantCodecHeights: map[string]int{"hevc": 2160},
		},
		{
			name:   "wildcard level does not cap hevc or av1 with h264 height",
			codecs: "*", target: "h264,hevc,av1", level: 41,
			wantLevels:       map[string]int{"h264": 41},
			wantCodecHeights: map[string]int{"h264": 1080},
		},
		{
			name:   "wildcard level on h264-only target caps global height",
			codecs: "*", target: "h264", level: 41,
			wantHeight: 1080,
			wantLevels: map[string]int{"h264": 41},
		},
		{
			name:   "decoderOnly keeps single-codec level off global height",
			codecs: "h264", target: "h264", level: 41, decoderOnly: true,
			wantLevels:       map[string]int{"h264": 41},
			wantCodecHeights: map[string]int{"h264": 1080},
		},
		{
			name:   "android mobile scales hevc level",
			codecs: "h265", target: "h264,hevc", level: 41, androidMobile: true,
			wantLevels:       map[string]int{"hevc": 123},
			wantCodecHeights: map[string]int{"hevc": 1080},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			var caps core.ClientCaps
			if c.androidMobile {
				caps.Product = "Plex for Android (Mobile)"
				caps.Platform = "Android"
			}
			limitTargetLevel(&caps, c.codecs, c.target, c.level, c.decoderOnly, "test")
			if caps.MaxHeight != c.wantHeight || !maps.Equal(caps.VideoLevels, c.wantLevels) || !maps.Equal(caps.VideoMaxHeights, c.wantCodecHeights) {
				t.Fatalf("got height=%d levels=%v heights=%v, want height=%d levels=%v heights=%v",
					caps.MaxHeight, caps.VideoLevels, caps.VideoMaxHeights, c.wantHeight, c.wantLevels, c.wantCodecHeights)
			}
		})
	}
}

func TestLimitTargetBitrate(t *testing.T) {
	for _, c := range []struct {
		name, codecs, target string
		kbps                 int
		decoderOnly          bool
		wantGlobal           int
		wantCodecBitrates    map[string]int
	}{
		{"h264 only on multi-codec target", "h264", "h264,hevc", 60000, false, 0, map[string]int{"h264": 60000}},
		{"h265 alias on roku target", "h265,vp9", "h264,mpeg4,h265", 16000, false, 0, map[string]int{"hevc": 16000}},
		{"all codecs covered", "h264,hevc", "h264,hevc", 40000, false, 40000, nil},
		{"wildcard", "*", "h264,hevc", 20000, false, 20000, nil},
		{"wildcard with decoderOnly", "*", "h264,hevc", 20000, true, 20000, nil},
		{"single codec with decoderOnly", "h264", "h264", 20000, true, 0, map[string]int{"h264": 20000}},
		{"empty target with specific codec", "h264", "", 20000, false, 0, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			var caps core.ClientCaps
			var opts core.DecideOptions
			limitTargetBitrate(&caps, &opts, c.codecs, c.target, c.kbps, c.decoderOnly)
			if caps.MaxBitrateKbps != c.wantGlobal || opts.MaxBitrateKbps != c.wantGlobal || !maps.Equal(caps.VideoMaxBitrates, c.wantCodecBitrates) {
				t.Fatalf("got global=%d opts=%d codecs=%v, want global=%d codecs=%v",
					caps.MaxBitrateKbps, opts.MaxBitrateKbps, caps.VideoMaxBitrates, c.wantGlobal, c.wantCodecBitrates)
			}
		})
	}
}

func TestRokuDLNAAliasAndSplitBitrateLimits(t *testing.T) {
	rule, ok := devicePlaybackRules["RokuDLNA-4400X-7.x"]
	if !ok {
		t.Fatal("missing RokuDLNA-4400X-7.x profile")
	}
	target := &rule.output[0]

	// 4K HEVC source: h265 alias limits are preserved (2160p, 16 Mbps) and H.264's
	// 1080p bound does not leak onto global MaxHeight; HEVC's 16 Mbps does not leak
	// onto H.264's 18 Mbps ceiling.
	hevc4K := core.MediaInfo{
		Container:   "mkv",
		BitrateKbps: 15000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, BitrateKbps: 14000},
			{Index: 1, Type: "audio", Codec: "aac", Channels: 2, BitrateKbps: 192},
		},
	}
	p := playRequest{caps: core.ClientCaps{VideoCodecs: []string{"h264", "hevc"}, MaxHeight: 2160}}
	applyDeviceTargetLimits(rule, target, hevc4K, &p)
	if p.caps.MaxHeight != 2160 || p.caps.MaxBitrateKbps != 0 {
		t.Fatalf("global limits polluted: maxHeight=%d maxBitrate=%d", p.caps.MaxHeight, p.caps.MaxBitrateKbps)
	}
	if p.caps.VideoMaxHeights["hevc"] != 2160 || p.caps.VideoMaxHeights["h264"] != 1080 {
		t.Fatalf("unexpected VideoMaxHeights: %v", p.caps.VideoMaxHeights)
	}
	if p.caps.VideoMaxBitrates["hevc"] != 16000 || p.caps.VideoMaxBitrates["h264"] != 18000 {
		t.Fatalf("unexpected VideoMaxBitrates: %v", p.caps.VideoMaxBitrates)
	}

	// 17 Mbps H.264 stays copied (under 18 Mbps H.264 cap, unaffected by 16 Mbps HEVC cap).
	h26417M := core.MediaInfo{
		Container:   "mkv",
		BitrateKbps: 17500,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, BitrateKbps: 17000},
			{Index: 1, Type: "audio", Codec: "aac", Channels: 2, BitrateKbps: 192},
		},
	}
	d := transcode.Decide(h26417M, p.caps, core.DecideOptions{DirectStream: true, Protocol: core.ProtocolHLS}, transcode.Policy{})
	if !d.VideoCopy {
		t.Fatalf("17 Mbps H.264 was wrongly blocked by HEVC 16 Mbps cap: %+v", d)
	}

	// 17 Mbps HEVC exceeds its 16 Mbps cap and must transcode.
	hevc17M := hevc4K
	hevc17M.BitrateKbps = 17500
	hevc17M.Streams = []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, BitrateKbps: 17000},
		{Index: 1, Type: "audio", Codec: "aac", Channels: 2, BitrateKbps: 192},
	}
	d = transcode.Decide(hevc17M, p.caps, core.DecideOptions{DirectStream: true, Protocol: core.ProtocolHLS}, transcode.Policy{})
	if d.VideoCopy {
		t.Fatalf("17 Mbps HEVC bypassed its 16 Mbps cap: %+v", d)
	}
}

func TestSamsungSplitBitrateKeepsHighBitrateHEVC(t *testing.T) {
	pr := &Request{
		Product: "Plex for Samsung", Platform: "Tizen", PlatformVersion: "9",
		Device: "24_KSUE_UB_T09", Model: "UE50DU7100KXXU",
		ProfileExtra: samsungReportedProfile,
	}
	p := playRequest{caps: pr.ClientCaps(0), protocol: core.ProtocolDASH}
	target := &deviceMediaRule{container: "mp4", video: "h264,hevc", audio: "aac", protocol: "dash", context: "all"}
	hevc70M := core.MediaInfo{
		Container:   "mkv",
		BitrateKbps: 71000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, BitrateKbps: 70000},
			{Index: 1, Type: "audio", Codec: "aac", Channels: 2, BitrateKbps: 192},
		},
	}
	applyExtraTranscodeTargetLimits(samsungReportedProfile, core.ProtocolDASH, target, hevc70M, &p)
	if p.caps.MaxBitrateKbps != 0 || p.caps.VideoMaxBitrates["h264"] != 60000 || p.caps.VideoMaxBitrates["hevc"] != 80000 {
		t.Fatalf("Samsung split bitrates = global:%d codecs:%v, want global:0 h264:60000 hevc:80000", p.caps.MaxBitrateKbps, p.caps.VideoMaxBitrates)
	}

	d := transcode.Decide(hevc70M, p.caps, core.DecideOptions{DirectStream: true, Protocol: core.ProtocolDASH}, transcode.Policy{})
	if !d.VideoCopy {
		t.Fatalf("70 Mbps HEVC was capped by Samsung H.264 60 Mbps limit: %+v", d)
	}

	h26470M := core.MediaInfo{
		Container:   "mkv",
		BitrateKbps: 71000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Width: 3840, Height: 2160, BitDepth: 8, Level: 51, BitrateKbps: 70000},
			{Index: 1, Type: "audio", Codec: "aac", Channels: 2, BitrateKbps: 192},
		},
	}
	d = transcode.Decide(h26470M, p.caps, core.DecideOptions{DirectStream: true, Protocol: core.ProtocolDASH}, transcode.Policy{})
	if d.VideoCopy || d.BitrateKbps > 60000+256 {
		t.Fatalf("70 Mbps H.264 bypassed Samsung 60 Mbps H.264 limit: %+v", d)
	}
}

func TestProfileExtraCodecScopedLimits(t *testing.T) {
	// An H.264-only video.height or video.bitrate limitation in ProfileExtra
	// must stay scoped to H.264 for any multi-codec client, not just Android TV.
	for _, client := range []Request{
		{Product: "Plex for iOS", Platform: "iOS", Device: "iPhone"},
		{Product: "Plex for Apple TV", Platform: "tvOS", Device: "Apple TV"},
		{Product: "Plex for Linux", Platform: "Linux", Model: "standalone"},
	} {
		t.Run(client.Product, func(t *testing.T) {
			pr := client
			pr.ProfileExtra = "add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.height&value=1080)" +
				"+add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.bitrate&value=12000)"
			caps := pr.ClientCaps(0)
			if caps.MaxHeight != 2160 || caps.VideoMaxHeights["h264"] != 1080 {
				t.Fatalf("h264 heights = max:%d codecs:%v, want max:2160 h264:1080", caps.MaxHeight, caps.VideoMaxHeights)
			}
			if caps.MaxBitrateKbps != 0 || caps.VideoMaxBitrates["h264"] != 12000 {
				t.Fatalf("bitrates = max:%d codecs:%v, want max:0 h264:12000", caps.MaxBitrateKbps, caps.VideoMaxBitrates)
			}

			prLevel := client
			prLevel.ProfileExtra = "add-limitation(scope=videoCodec&scopeName=h265&type=upperBound&name=video.level&value=120)"
			capsLevel := prLevel.ClientCaps(0)
			if capsLevel.MaxHeight != 2160 || capsLevel.VideoLevels["hevc"] != 120 || capsLevel.VideoMaxHeights["hevc"] != 1080 {
				t.Fatalf("hevc level = max:%d levels:%v heights:%v, want max:2160 hevc:120/1080",
					capsLevel.MaxHeight, capsLevel.VideoLevels, capsLevel.VideoMaxHeights)
			}
		})
	}

	// When every codec on the client is bounded (Apple TV decodes h264 and hevc),
	// the client-wide MaxHeight drops to the tallest codec ceiling.
	atvAll := (&Request{
		Product: "Plex for Apple TV", Platform: "tvOS", Device: "Apple TV",
		ProfileExtra: "add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.height&value=1080)" +
			"+add-limitation(scope=videoCodec&scopeName=hevc&type=upperBound&name=video.level&value=120)",
	}).ClientCaps(0)
	if atvAll.MaxHeight != 1080 || !atvAll.ExplicitMaxHeight {
		t.Fatalf("all decoders bounded = max:%d explicit:%v, want 1080 true", atvAll.MaxHeight, atvAll.ExplicitMaxHeight)
	}
}
