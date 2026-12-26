package releaseparse

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestStereoReleaseNames(t *testing.T) {
	for name, want := range map[string]string{
		"Film{3D}+1080p.mkv": "3D",
		"The Hobbit The Desolation of Smaug (2013) 3D HSBS 1080p BR H264 DD 5.1+ nickarad": "HSBS",
		"The.Avengers.2012.1080p.BluRay.3D.H-SBS.DTS.x264-PublicHD":                        "HSBS",
		"Film.2020.3D.HSBS.1080p":             "HSBS",
		"Film (2020) [3D-SBS] 1080p":          "SBS",
		"Film.Half-SBS.1080p.mkv":             "HSBS",
		"Film_2020_H-SBS_1080p":               "HSBS",
		"Film.2020.Half.OU.1080p":             "HOU",
		"Film.2020.3D.BluRay":                 "3D",
		"Film.2020.1080p.BD3D.ISO":            "MVC",
		"Film.2020.1080p.MV-HEVC.mkv":         "MV-HEVC",
		"Film.2020.1080p.MVHEVC.mkv":          "MV-HEVC",
		"Film.2020.MVC.BDMV":                  "MVC",
		"Film [2020] {FSBS} 1080p":            "FSBS",
		"Film.2020.FOU.1080p":                 "FOU",
		"Film.2020.TAB.1080p":                 "TAB",
		"[Group] Anime - 03 [1080p][SBS].mkv": "SBS",
		"3D Printing Explained (2020) 1080p":  "",
		"The SBS Story (2017) 1080p":          "",
		"Toy Story 3 (2010) BluRay":           "",
		"Adventure in 3D (2019) 1080p":        "",
		"The Film (2017) 1080p x264-GROUP3D":  "",
	} {
		t.Run(name, func(t *testing.T) {
			if got := Parse(name).Stereo3D; got != want {
				t.Errorf("Parse layout = %q, want %q", got, want)
			}
			if got := StereoName(name); got != want {
				t.Errorf("filename layout = %q, want %q", got, want)
			}
		})
	}
}

func TestStereoLayoutUsesProbeOverNames(t *testing.T) {
	r := core.Release{Name: "Film.2020.3D.BluRay", FileName: "Film.2020.HSBS.mkv"}
	media := core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Stereo3D: "2D"}}}
	if layout := StereoLayout(r, "", media); IsStereo(layout) {
		t.Errorf("explicit mono probe returned stereo layout %q", layout)
	}
	if layout := StereoLayout(core.Release{FileName: r.FileName}, "", core.MediaInfo{}); layout != "HSBS" {
		t.Errorf("file hint layout = %q, want HSBS", layout)
	}
}

func TestAutoStereoModes(t *testing.T) {
	quest := core.ClientCaps{Product: "Plex for Meta Quest", Platform: "Android"}
	tv := core.ClientCaps{Product: "Plex for Apple TV", Platform: "tvOS"}
	for _, tc := range []struct {
		name, layout, mode string
		caps               core.ClientCaps
		want               bool
	}{
		{"quest unset prefers HSBS", "HSBS", "", quest, true},
		{"quest unset prefers HOU", "HOU", "", quest, true},
		{"quest unset skips MVC", "MVC", "", quest, false},
		{"quest explicit off skips HSBS", "HSBS", core.ThreeDOff, quest, false},
		{"non-quest unset skips HSBS", "HSBS", "", tv, false},
		{"non-quest prefer allows HSBS", "HSBS", core.ThreeDPrefer, tv, true},
		{"non-quest explicit off skips HSBS", "HSBS", core.ThreeDOff, tv, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AutoStereo(tc.layout, tc.mode, tc.caps); got != tc.want {
				t.Fatalf("AutoStereo(%q, %q) = %t, want %t", tc.layout, tc.mode, got, tc.want)
			}
		})
	}
}

func TestKindAutoSourcePreservesAutomaticProfiles(t *testing.T) {
	quest := core.ClientCaps{Product: "Plex for Meta Quest", Platform: "Android"}
	for _, allow := range []bool{false, true} {
		for _, policy := range []core.KindStereoPolicy{
			{Client: quest}, {Mode: core.ThreeDPrefer}, {Mode: core.ThreeDRequire},
		} {
			if !KindAutoSource("HSBS", allow, policy) {
				t.Fatalf("compatible automatic stereo rejected: allow=%t policy=%+v", allow, policy)
			}
		}
		if KindAutoSource("HSBS", allow, core.KindStereoPolicy{Client: quest, Mode: core.ThreeDOff}) {
			t.Fatalf("explicit 3D Off ignored: allow=%t", allow)
		}
	}
	if !KindAutoSource("2D", false, core.KindStereoPolicy{Mode: core.ThreeDRequire}) {
		t.Fatal("existing flat plugin content must keep playing without an opt-in")
	}
}
