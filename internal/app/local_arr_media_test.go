package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/collections"
)

// #1742: Radarr and Sonarr report a file's codec and bit depth, not its
// profile or pixel format. The stored facts keep exactly what Arr reported,
// in ffprobe's codec names, and leave the other two unknown.
func TestLocalArrFileVideoFacts(t *testing.T) {
	for _, tc := range []struct {
		arrCodec string
		depth    int
		codec    string
	}{
		{"x265", 10, "hevc"},
		{"HEVC", 10, "hevc"},
		{"h265", 8, "hevc"},
		{"x264", 8, "h264"},
		{"AVC", 8, "h264"},
		{"AV1", 10, "av1"},
		{"VP9", 8, "vp9"},
		{"MPEG2", 8, "mpeg2video"},
		{"XviD", 8, "mpeg4"},
		{"VC1", 8, "vc1"},
	} {
		file := collections.ArrFile{ID: 7, Path: "/media/Film (2024)/film.mkv", Size: 40 << 30,
			MediaInfo: &collections.ArrFileMediaInfo{VideoCodec: tc.arrCodec, VideoBitDepth: tc.depth,
				Width: 3840, Height: 2160, VideoDynamicRangeType: "HDR10", VideoDynamicRange: "HDR"}}
		indexed := localArrFile("radarr", "http://radarr.invalid", file, 120)
		v := indexed.Info.Video()
		if v == nil || v.Codec != tc.codec || v.BitDepth != tc.depth || v.Profile != "" || v.PixelFormat != "" {
			t.Fatalf("%s %d-bit: video facts %+v", tc.arrCodec, tc.depth, v)
		}
	}
}
