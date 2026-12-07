package mediabrowser

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func languageVersionSelector(lang string) string {
	slot := struct {
		Kind     string `json:"k"`
		Language string `json:"l,omitempty"`
	}{Kind: "language", Language: lang}
	b, _ := json.Marshal(slot)
	return frontend.VersionSelectorPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// A per-language version's DefaultAudioStreamIndex is its own
// language's track; every other version is untouched (#1148).
func TestApplyLanguageVersionAudioDefault(t *testing.T) {
	media := frontend.MediaInfo{Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Default: true},
		{Index: 1, Type: "audio", Codec: "eac3", Language: "eng", Default: true},
		{Index: 2, Type: "audio", Codec: "aac", Language: "ita"},
	}}

	source := map[string]any{"DefaultAudioStreamIndex": 1}
	applyLanguageVersionAudioDefault(source, media, languageVersionSelector("italian"))
	if source["DefaultAudioStreamIndex"] != 2 {
		t.Fatalf("language slot default = %v, want Italian stream 2", source["DefaultAudioStreamIndex"])
	}

	for _, selector := range []string{"", core.KindAutoVersionID, "release-id", languageVersionSelector("french")} {
		source := map[string]any{"DefaultAudioStreamIndex": 1}
		applyLanguageVersionAudioDefault(source, media, selector)
		if source["DefaultAudioStreamIndex"] != 1 {
			t.Fatalf("selector %q changed default to %v", selector, source["DefaultAudioStreamIndex"])
		}
	}

	estimated := media
	estimated.Estimated = true
	source = map[string]any{}
	applyLanguageVersionAudioDefault(source, estimated, languageVersionSelector("italian"))
	if _, ok := source["DefaultAudioStreamIndex"]; ok {
		t.Fatal("estimate claimed a default audio stream")
	}
}
