package releaseparse

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestVersionLabelShowsAudioLanguages(t *testing.T) {
	rel := core.Release{Info: core.ReleaseInfo{Height: 1080, Source: core.SourceBluRay, AudioCodec: "aac", Channels: "2.0", Languages: []string{"italian", "japanese"}}}
	if got, want := VersionLabel(rel, 0), "1080p Blu-ray · AAC 2.0 · ITA/JPN"; got != want {
		t.Errorf("label = %q, want %q", got, want)
	}
	// A bare MULTI names no language, so the label stays silent.
	rel.Info.Languages = []string{LanguageMulti}
	if got, want := VersionLabel(rel, 0), "1080p Blu-ray · AAC 2.0"; got != want {
		t.Errorf("bare MULTI label = %q, want %q", got, want)
	}
	// A probe's real tracks replace the name's declared languages.
	probed := core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "video", Height: 1080, Width: 1920},
		{Type: "audio", Codec: "aac", Language: "eng"},
		{Type: "audio", Codec: "aac", Language: "ja"},
	}}
	if got := VersionLabelFromMedia(rel, probed); got != "1080p Blu-ray · AAC 2.0 · ENG/JPN" {
		t.Errorf("probed label = %q", got)
	}
	// An estimate's invented tracks do not.
	probed.Estimated = true
	if got := VersionLabelFromMedia(rel, probed); got != "1080p Blu-ray · AAC 2.0" {
		t.Errorf("estimated label = %q", got)
	}
	if got := LanguageCode("pt-BR"); got != "PT-BR" {
		t.Errorf("LanguageCode(pt-BR) = %q", got)
	}
	if got := LanguageCode("multi"); got != "" {
		t.Errorf("LanguageCode(multi) = %q", got)
	}
}

func TestVersionLabelDistinguishesFrenchRegions(t *testing.T) {
	for _, tc := range []struct{ tag, code, display string }{
		{"VFF", "FR-FR", "French (France)"},
		{"VFQ", "FR-CA", "French (Canada)"},
	} {
		name := "Movie.2019." + tc.tag + ".1080p.BluRay.x264-GRP"
		rel := core.Release{Name: name, Info: Parse(name)}
		if got, want := VersionLabel(rel, 0), "1080p Blu-ray · "+tc.code; got != want {
			t.Errorf("%s label = %q, want %q", tc.tag, got, want)
		}
		if got := LanguageDisplayName(tc.code); got != tc.display {
			t.Errorf("%s display name = %q, want %q", tc.code, got, tc.display)
		}
	}
}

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
