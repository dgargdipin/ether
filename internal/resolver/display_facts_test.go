package resolver

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestDisplayFactsCarrySourceChannelsAtmosGroupAndRangeToken(t *testing.T) {
	rel := core.Release{
		Name: "Dune.Part.Two.2024.2160p.BluRay.REMUX.HEVC.DV.HDR10+.TrueHD.Atmos.5.1-FRAMESTOR",
		Size: 91700000000,
		Info: core.ReleaseInfo{
			Height: 2160, Source: core.SourceBluRay, VideoCodec: "hevc", AudioCodec: "truehd",
			Atmos: true, Channels: "5.1", Group: "FRAMESTOR", HDR10: true, DolbyVision: true, Container: "mkv",
		},
	}
	facts := displayFactsFromRelease(rel)
	if facts == nil {
		t.Fatal("facts nil")
	}
	if facts.Source != "bluray" || facts.Channels != "5.1" || !facts.Atmos || facts.Group != "FRAMESTOR" {
		t.Fatalf("facts %+v", facts)
	}
	// DV outranks the HDR10+ token a DV release name also carries.
	if facts.DynamicRange != "DV" {
		t.Fatalf("range %q", facts.DynamicRange)
	}
	if facts.Size != rel.Size {
		t.Fatalf("size %d", facts.Size)
	}
}

func TestDisplayFactsRangeTokensAreBoundaryAware(t *testing.T) {
	cases := []struct {
		name string
		want string
	}{
		{"Show.S01E02.1080p.WEBRIP.SDR.X265.DDP5.1-GRP", "SDR"},
		{"Movie.2024.2160p.WEBDL.HDR10+.HEVC-GRP", "HDR10+"},
		{"Movie.2024.2160p.HLG.HEVC-GRP", "HLG"},
		{"Movie.2024.HDR10.HEVC-GRP", "HDR10"},
		{"Movie.2024.2160p.HEVC-GRP", ""},
		{"SDRama.2024.1080p.GRP", ""},
	}
	for _, c := range cases {
		rel := core.Release{Name: c.name, Info: core.ReleaseInfo{Height: 1080}}
		facts := displayFactsFromRelease(rel)
		got := ""
		if facts != nil {
			got = facts.DynamicRange
		}
		if got != c.want {
			t.Fatalf("%s: range %q want %q", c.name, got, c.want)
		}
	}
}

func TestDisplayFactsNilWithoutTokens(t *testing.T) {
	if facts := displayFactsFromRelease(core.Release{Name: "Unknown.Title.2024"}); facts != nil {
		t.Fatalf("facts %+v want nil", facts)
	}
}
