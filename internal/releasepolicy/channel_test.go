package releasepolicy

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestChannelSourcePolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		info    core.ReleaseInfo
		size    int64
		allowed bool
	}{
		{name: "Film.1999.1080p.WEB-DL.x264-GRP", size: 3_000_000_000, allowed: true},
		{name: "Film.1999.1080p.BluRay.x265-GRP", size: 3_000_000_000, allowed: true},
		{name: "Film.1999.720p.BluRay.x264-GRP", size: 1_000_000_000, allowed: true},
		{name: "Film.1999.2160p.WEB-DL.x265-GRP", size: 1_000_000_000},
		{name: "Film.1999.1080p.BluRay.REMUX.x264-GRP", size: 1_000_000_000},
		{name: "Film.1999.1080p.BDMV-GRP", size: 1_000_000_000},
		{name: "Film.1999.1080p.BluRay.iso", size: 1_000_000_000},
		{name: "Film.1999.1080p.COMPLETE.BLURAY-GRP", size: 1_000_000_000},
		{name: "Film.1999.1080p.BD50-GRP", size: 1_000_000_000},
		{name: "Film.1999.1080p.WEB-DL.x264-GRP", info: core.ReleaseInfo{Height: 2160}, size: 1_000_000_000},
		{name: "Film.1999.1080p.WEB-DL.x264-GRP", info: core.ReleaseInfo{Source: core.SourceRemux}, size: 1_000_000_000},
		{name: "Film.1999.1080p.WEB-DL.x264-GRP", size: 4_500_000_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := core.Release{Name: tc.name, Info: tc.info, Size: tc.size}
			if got := ChannelSourceAllowed(r, 2*time.Hour, core.ClientCaps{BroadcastBitrateKbps: 6000}); got != tc.allowed {
				t.Fatalf("allowed=%v want %v", got, tc.allowed)
			}
		})
	}
}

func TestPreloadedChannelSourcePolicy(t *testing.T) {
	caps := core.ClientCaps{BroadcastBitrateKbps: 3000, BroadcastPreloadSource: true}
	for _, tc := range []struct {
		name    string
		allowed bool
	}{
		{"Film.1999.1080p.WEB-DL.x264-GRP", true},
		{"Film.1999.1080p.BluRay.REMUX.x264-GRP", true},
		{"Film.1999.1080p.WEB-DL.HDR10.x265-GRP", false},
		{"Film.1999.1080p.WEB-DL.HLG.x265-GRP", false},
		{"Film.1999.1080p.WEB-DL.DV.x265-GRP", false},
		{"Film.1999.1080p.BDMV-GRP", false},
		{"Film.1999.1080p.3D.HSBS.x264-GRP", false},
		{"Film.1999.2160p.WEB-DL.x265-GRP", false},
	} {
		r := core.Release{Name: tc.name, Size: 12_000_000_000}
		if got := ChannelSourceAllowed(r, 90*time.Minute, caps); got != tc.allowed {
			t.Errorf("%s allowed=%v, want %v", tc.name, got, tc.allowed)
		}
	}
	r := core.Release{Name: "Film.1999.Pack", Size: 18_000_000_000}
	info := core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Width: 1920, Height: 1080, ColorTransfer: "bt709"}}}
	if !ChannelPreloadMediaAllowed(r, "Film.mkv", info, caps) {
		t.Fatal("actual 1080p SDR member was blocked")
	}
	v := &info.Streams[0]
	v.ColorTransfer = "arib-std-b67"
	if ChannelPreloadMediaAllowed(r, "Film.mkv", info, caps) {
		t.Fatal("opened HLG escaped the listing check")
	}
	v.ColorTransfer, v.DolbyVision = "bt709", true
	if ChannelPreloadMediaAllowed(r, "Film.mkv", info, caps) {
		t.Fatal("opened Dolby Vision escaped the listing check")
	}
	v.DolbyVision, v.Width, v.Height = false, 3840, 2160
	if ChannelPreloadMediaAllowed(r, "Film.mkv", info, caps) {
		t.Fatal("opened UHD escaped the listing check")
	}
}

func TestUHDChannelSourceRequiresQualifiedEarlyPreparation(t *testing.T) {
	qualified := core.ClientCaps{BroadcastBitrateKbps: 6000, BroadcastPreloadSource: true, BroadcastSourceMaxHeight: 2160}
	ordinary := qualified
	ordinary.BroadcastPreloadSource = false
	sdr := qualified
	sdr.BroadcastSourceMaxHeight = 0
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"Film.1999.2160p.WEB-DL.HEVC", true},
		{"Film.1999.2160p.BluRay.REMUX.HDR10+.HEVC", true},
		{"Film.1999.2160p.WEB-DL.HLG.HEVC", true},
		{"Film.1999.2160p.WEB-DL.DV.HEVC", true},
		{"Film.1999.4320p.WEB-DL.HEVC", false},
		{"Film.1999.2160p.COMPLETE.UHD.BDMV", false},
		{"Film.1999.2160p.BluRay.iso", false},
		{"Film.1999.2160p.3D.HSBS.HEVC", false},
	} {
		r := core.Release{Name: tc.name, Size: 40_000_000_000}
		if got := ChannelSourceAllowed(r, 2*time.Hour, qualified); got != tc.want {
			t.Errorf("%s admitted=%v, want %v", tc.name, got, tc.want)
		}
		if ChannelSourceAllowed(r, 2*time.Hour, ordinary) || ChannelSourceAllowed(r, 2*time.Hour, sdr) {
			t.Errorf("%s escaped into the cold or 1080p source choices", tc.name)
		}
	}
	base := core.Release{Name: "Film.1999.1080p.WEB-DL.HEVC", Size: 2_000_000_000}
	if !ChannelSourceAllowed(base, 2*time.Hour, ordinary) {
		t.Fatal("ordinary opening or recovery rejected the beta-compatible copy")
	}
}

func TestUHDChannelChecksOpenedColorAndBaseLayer(t *testing.T) {
	caps := core.ClientCaps{BroadcastBitrateKbps: 6000, BroadcastPreloadSource: true, BroadcastSourceMaxHeight: 2160}
	r := core.Release{Name: "Film.1999.Pack"}
	yes, no := true, false
	for _, tc := range []struct {
		name, transfer  string
		profile, compat int
		base, hdr10plus *bool
		want            bool
	}{
		{name: "SDR", transfer: "bt709", want: true},
		{name: "untagged PQ", transfer: "smpte2084", want: true},
		{name: "HDR10+", transfer: "smpte2084", hdr10plus: &yes, want: true},
		{name: "HLG", transfer: "arib-std-b67", want: true},
		{name: "DV 5", profile: 5, transfer: "smpte2084"},
		{name: "DV 7 HDR10 base", profile: 7, compat: 6, base: &yes, want: true},
		{name: "DV 7 missing base", profile: 7, compat: 6, base: &no},
		{name: "DV 8 HDR10 base", profile: 8, compat: 1, want: true},
		{name: "DV 8 SDR base", profile: 8, compat: 2, want: true},
		{name: "DV 8 HLG base", profile: 8, compat: 4, want: true},
		{name: "DV 8 unknown base", profile: 8},
		{name: "DV 10", profile: 10, compat: 1},
	} {
		info := core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{{
			Type: "video", Width: 3840, Height: 2160, ColorTransfer: tc.transfer, HDR10Plus: tc.hdr10plus,
			DolbyVision: tc.profile != 0, DolbyVisionProfile: tc.profile, DolbyVisionCompatibilityID: tc.compat, DolbyVisionBLPresent: tc.base,
		}}}
		if got := ChannelPreloadMediaAllowed(r, "Movie.mkv", info, caps); got != tc.want {
			t.Errorf("%s admitted=%v, want %v", tc.name, got, tc.want)
		}
		if ChannelPreloadMediaAllowed(r, "Movie.iso", info, caps) || ChannelPreloadMediaAllowed(r, "Movie.3D.HSBS.mkv", info, caps) {
			t.Errorf("%s admitted an opened disc image or stereo pack member", tc.name)
		}
		info.Estimated = true
		if ChannelPreloadMediaAllowed(r, "Movie.mkv", info, caps) {
			t.Errorf("%s admitted unverified media facts", tc.name)
		}
	}
}
