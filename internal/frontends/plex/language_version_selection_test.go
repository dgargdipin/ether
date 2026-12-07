package plex

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func languageSlotSelectorForTest(lang string) string {
	slot := struct {
		Kind     string `json:"k"`
		Language string `json:"l,omitempty"`
	}{Kind: "language", Language: lang}
	b, _ := json.Marshal(slot)
	return frontend.VersionSelectorPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// A per-language version's stream list selects its own language's
// track; every other version keeps the viewer's selection (#1148).
func TestLanguageVersionSelection(t *testing.T) {
	info := core.MediaInfo{Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc"},
		{Index: 1, Type: "audio", Codec: "eac3", Language: "eng", Default: true},
		{Index: 2, Type: "audio", Codec: "aac", Language: "ita"},
	}}
	base := selection{audio: 1, audioSet: true, audioStream: &info.Streams[1], subtitle: -1}

	got := languageVersionSelection(base, info, languageSlotSelectorForTest("italian"))
	if got.audio != 2 || !got.audioSet || got.audioStream == nil || got.audioStream.Index != 2 {
		t.Fatalf("language slot selection = %+v, want Italian track", got)
	}
	// The badge and the plan use one picker: same stream the broker
	// would decide on.
	if pos := frontend.AudioPositionForLanguage(info, "italian"); pos != got.audio {
		t.Fatalf("picker position %d != selection %d", pos, got.audio)
	}

	for _, selector := range []string{"", core.KindAutoVersionID, "release-id", languageSlotSelectorForTest("french")} {
		if got := languageVersionSelection(base, info, selector); got.audio != 1 {
			t.Fatalf("selector %q changed selection to %d", selector, got.audio)
		}
	}
}
