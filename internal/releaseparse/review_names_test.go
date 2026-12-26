package releaseparse

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestNumericEpisodeNamesAndRangeSyntax(t *testing.T) {
	for _, tc := range []struct {
		name string
		want []int
	}{
		{"House - S06E14 - 5 to 9", []int{14}},
		{"Black Mirror - S01E02 - 15 Million Merits", []int{2}},
		{"Show.S01E02-04.1080p", []int{2, 3, 4}},
		{"Show S01E02 - E04 1080p", []int{2, 3, 4}},
		{"Show.S01E02E04.1080p", []int{2, 4}},
	} {
		if got := Parse(tc.name).Episodes; !slices.Equal(got, tc.want) {
			t.Errorf("%q: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestTitleWebAndDTSCodecBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source core.Source
		audio  string
	}{
		{"Charlottes.Web.2006.DVDRip.DTS-x264", core.SourceDVD, "dts"},
		{"Charlottes.Web.2006.mkv", core.SourceUnknown, ""},
		{"Charlottes.Web.2006.1080p.WEB.x264", core.SourceWEBDL, ""},
		{"Cam.2018.1080p.WEB.x264", core.SourceWEBDL, ""},
		{"Film.2024.1080p.WEB-DL.DTS:X.HEVC", core.SourceWEBDL, "dtshd"},
		{"Film.2024.1080p.BluRay.DTS-HD.MA.x264", core.SourceBluRay, "dtshd"},
	} {
		got := Parse(tc.name)
		if got.Source != tc.source || got.AudioCodec != tc.audio {
			t.Errorf("%q: got source %s audio %q, want %s %q", tc.name, got.Source, got.AudioCodec, tc.source, tc.audio)
		}
	}
}
