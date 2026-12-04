package releaseparse

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestVersionLabelForDiscBackups(t *testing.T) {
	for _, tc := range []struct {
		name string
		info core.ReleaseInfo
		size int64
		want string
	}{
		{"Film.DVD9.PROPER-Uploader", core.ReleaseInfo{Group: "Uploader"}, 9*(1<<30) + 410*(1<<20), "DVD · SD · 9.4 GB"},
		{"Film.1080p.BDMV-Group", core.ReleaseInfo{Height: 1080, AudioCodec: "truehd", Channels: "7.1"}, 24*(1<<30) + 512*(1<<20), "Blu-ray · 1080p · TrueHD 7.1 · 24.5 GB"},
		{"Film.UHD.Complete.Blu-ray-Group", core.ReleaseInfo{HDR10: true, Atmos: true, Edition: "REPACK"}, 0, "UHD Blu-ray · 4K HDR10 · Atmos"},
		{"Film.1080p.BluRay.Remux-Group", core.ReleaseInfo{Height: 1080, Source: core.SourceRemux, AudioCodec: "Uploader", Channels: "tracker"}, 0, "1080p Remux"},
	} {
		if got := VersionLabel(core.Release{Name: tc.name, Info: tc.info}, tc.size); got != tc.want {
			t.Errorf("%s: label = %q, want %q", tc.name, got, tc.want)
		}
	}
}
