package playback

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

func failoverAudioLanguages(info core.MediaInfo, decision *core.Decision, preferences []string) []string {
	var first, defaultAudio *core.StreamInfo
	for i := range info.Streams {
		track := &info.Streams[i]
		if track.Type != "audio" {
			continue
		}
		if decision != nil && track.Index == decision.AudioStream {
			return append(langtag.EffectiveLanguages(track.Language, track.Title), preferences...)
		}
		if first == nil {
			first = track
		}
		if track.Default && defaultAudio == nil {
			defaultAudio = track
		}
	}
	if pos := releasepolicy.AudioPositionForLanguage(info, info.PreferredAudioLanguage); pos >= 0 {
		defaultAudio = &info.Streams[pos]
	}
	if defaultAudio == nil {
		defaultAudio = first
	}
	if defaultAudio != nil {
		return append(langtag.EffectiveLanguages(defaultAudio.Language, defaultAudio.Title), preferences...)
	}
	return preferences
}

func failoverAudioTrack(info core.MediaInfo, wanted []string) (position int, language string) {
	for _, lang := range wanted {
		if pos := releasepolicy.AudioPositionForLanguage(info, lang); pos >= 0 {
			return pos, lang
		}
	}
	return -1, ""
}

func failoverAudioRank(rel core.Release, info core.MediaInfo, wanted []string) int {
	if pos, _ := failoverAudioTrack(info, wanted); pos >= 0 {
		if info.Streams[pos].Default {
			return 0
		}
		return 1
	}
	if evidence := audioLanguageEvidenceFor(rel, info, wanted, ""); evidence >= core.AudioNamed {
		return 2
	}
	return 3
}
