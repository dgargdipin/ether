package frontend

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/trackmatch"
)

func TestPickAudioPrefersTitledRegionalFrench(t *testing.T) {
	info := core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "video"},
		{Type: "audio", Language: "fre", Title: "VFQ"},
		{Type: "audio", Language: "fre", Title: "VFI"},
		{Type: "audio", Language: "fre", Title: "VFF"},
		{Type: "audio", Language: "eng", Title: "VO"},
	}}
	if got := PickAudio(info, []string{"fr-FR"}); got != 3 {
		t.Fatalf("fr-FR picked stream %d, want the VFF track (3)", got)
	}
	info.Streams = []core.StreamInfo{info.Streams[0], info.Streams[1], info.Streams[2], info.Streams[4]}
	if got := PickAudio(info, []string{"fr-FR"}); got != 2 {
		t.Fatalf("without VFF picked %d, want VFI (2) before VFQ", got)
	}
	if got := PickAudio(info, []string{"fr-CA"}); got != 1 {
		t.Fatalf("fr-CA picked %d, want VFQ (1)", got)
	}
}

func TestPickAudioKeepsTitleLanguageForGenericPreference(t *testing.T) {
	info := core.MediaInfo{PreferredAudioLanguage: "fr", Streams: []core.StreamInfo{
		{Type: "video"},
		{Type: "audio", Language: "eng", Title: "Stereo"},
		{Type: "audio", Language: "und", Title: "French"},
	}}
	if got := PickAudio(info, nil); got != 2 {
		t.Fatalf("fr picked %d, want the untagged track titled French (2)", got)
	}
	info.Streams[2].Language = ""
	if got := PickAudio(info, nil); got != 2 {
		t.Fatalf("fr picked %d, want the title-only French track (2)", got)
	}
}

func TestPickAudioParsesExtendedRegionalTags(t *testing.T) {
	info := core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "video"},
		{Type: "audio", Language: "fre", Title: "VFQ"},
		{Type: "audio", Language: "fre", Title: "VFF"},
	}}
	for _, want := range []string{"fr-Latn-FR", "fr_FR", "FR-fr"} {
		if got := PickAudio(info, []string{want}); got != 2 {
			t.Errorf("%s picked %d, want the VFF track (2)", want, got)
		}
	}
	// A script is not a region: the first French track still plays.
	if got := PickAudio(info, []string{"fr-Latn"}); got != 1 {
		t.Errorf("fr-Latn picked %d, want the first French track (1)", got)
	}
}

func TestAudioLanguageTierKeepsUnrelatedBareLanguage(t *testing.T) {
	mixed := core.StreamInfo{Type: "audio", Language: "mul", Title: "VFQ / English"}
	if got := trackmatch.Describe(mixed).Languages; len(got) < 2 {
		t.Fatalf("the title no longer names two languages: %v", got)
	}
	if audioLanguageTier("en-US", mixed, false) == 0 {
		t.Error("the region named for French dropped the bare English beside it")
	}
	if got, other := audioLanguageTier("fr-CA", mixed, false), audioLanguageTier("fr-FR", mixed, false); got <= other {
		t.Errorf("fr-CA ranks %d, want more than fr-FR's %d", got, other)
	}
}
