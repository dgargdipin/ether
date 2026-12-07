package sessions

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// applyLanguageSlotAudio defaults a plan's audio to the track in the
// language of the per-language version slot the viewer picked, when
// the opened source carries one. selectors are the identities the
// plan already holds for the chosen version (the fulfilled slot, the
// chosen variant, the requested version); the first per-language
// slot among them names the language. An audio choice the client
// itself set (intent.AudioSet) always stands. It reports whether it
// set the track.
func applyLanguageSlotAudio(intent *frontend.PlayIntent, info core.MediaInfo, selectors ...string) bool {
	if intent.AudioSet {
		return false
	}
	lang := ""
	for _, selector := range selectors {
		if l := core.VersionSlotLanguage(selector); l != "" {
			lang = l
			break
		}
	}
	if lang == "" {
		return false
	}
	index := releasepolicy.AudioStreamForLanguage(info, lang)
	if index < 0 {
		return false
	}
	intent.Options.AudioStream, intent.AudioSet = index, true
	return true
}
