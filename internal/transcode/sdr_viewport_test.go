package transcode

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestDecideSDRViewport(t *testing.T) {
	for _, tc := range []struct {
		name, transfer            string
		dvProfile                 int
		sourceWidth, sourceHeight int
		width, height, discHeight int
		wantWidth, wantHeight     int
		wantCopy, wantToneMap     bool
	}{
		{"HDR10 width bound", "smpte2084", 0, 3840, 1600, 1920, 1080, 0, 1920, 800, false, true},
		{"HLG height bound", "arib-std-b67", 0, 3840, 2160, 2560, 720, 0, 1280, 720, false, true},
		{"Dolby Vision profile 5", "", 5, 3840, 2160, 1920, 1080, 0, 1920, 1080, false, true},
		{"Dolby Vision SDR base layer", "", 8, 3840, 2160, 1920, 1080, 0, 1920, 1080, false, false},
		{"SDR source ignores viewport", "", 0, 3840, 2160, 1920, 1080, 0, 3840, 2160, true, false},
		{"HDR below viewport stays at source size", "smpte2084", 0, 1280, 720, 1920, 1080, 0, 1280, 720, false, true},
		{"disc height budget stays in effect", "smpte2084", 0, 3840, 2160, 0, 0, 720, 1280, 720, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			video := core.StreamInfo{Type: "video", Codec: "hevc", Width: tc.sourceWidth, Height: tc.sourceHeight,
				ColorTransfer: tc.transfer, DolbyVision: tc.dvProfile != 0, DolbyVisionProfile: tc.dvProfile}
			if tc.dvProfile == 8 {
				video.DolbyVisionCompatibilityID = 2 // Profile 8.2 has an SDR base layer.
			}
			info := core.MediaInfo{Container: "mp4", Streams: []core.StreamInfo{video}}
			caps := core.ClientCaps{VideoCodecs: []string{"h264", "hevc"}, Containers: []string{"mp4"}}
			opts := allow()
			opts.SDRViewportMaxWidth, opts.SDRViewportMaxHeight = tc.width, tc.height
			opts.ToneMapMaxHeight = tc.discHeight
			d := Decide(info, caps, opts, Policy{HEVCEncoder: true})
			w, h := displayOutputSize(&video, d.MaxHeight)
			if w != tc.wantWidth || h != tc.wantHeight || d.VideoCopy != tc.wantCopy || d.ToneMap != tc.wantToneMap {
				t.Fatalf("got %dx%d, decision %+v; want %dx%d, copy=%t, tone map=%t", w, h, d, tc.wantWidth, tc.wantHeight, tc.wantCopy, tc.wantToneMap)
			}
		})
	}
}
