package core

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

func slotSelectorForTest(kind, lang string) string {
	slot := struct {
		Kind     string `json:"k"`
		Language string `json:"l,omitempty"`
	}{Kind: kind, Language: lang}
	b, _ := json.Marshal(slot)
	return VersionSelectorPrefix + base64.RawURLEncoding.EncodeToString(b)
}

func TestVersionSlotLanguage(t *testing.T) {
	if got := VersionSlotLanguage(slotSelectorForTest("language", "italian")); got != "italian" {
		t.Errorf("language slot = %q, want italian", got)
	}
	for _, selector := range []string{
		"",
		KindAutoVersionID,
		slotSelectorForTest("tier", ""),
		slotSelectorForTest("language", ""),
		"some-release-id",
		VersionSelectorPrefix + "not-base64!",
	} {
		if got := VersionSlotLanguage(selector); got != "" {
			t.Errorf("VersionSlotLanguage(%q) = %q, want empty", selector, got)
		}
	}
}
