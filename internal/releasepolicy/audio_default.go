package releasepolicy

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// audioLanguagePosition returns the position in streams of the audio
// track a viewer asking for lang should hear first: the first main
// (non-commentary, non-AD) track in that language, else the first
// matching track. -1 when no audio stream is in lang. A stream's
// language is its container tag, refined by its title the way
// ProbedAudioLanguages reads them.
func audioLanguagePosition(streams []core.StreamInfo, lang string) int {
	if lang == "" {
		return -1
	}
	matching := -1
	for i, st := range streams {
		if st.Type != "audio" {
			continue
		}
		matched := releaseparse.LanguageMatch(st.Language, lang) != releaseparse.LanguageNoMatch
		if !matched {
			for _, tag := range langtag.EffectiveLanguages(st.Language, st.Title) {
				if releaseparse.LanguageMatch(tag, lang) != releaseparse.LanguageNoMatch {
					matched = true
					break
				}
			}
		}
		if !matched {
			continue
		}
		if langtag.TrackRole(st.Title, st.Commentary, st.VisualImpaired) == langtag.RoleMain {
			return i
		}
		if matching < 0 {
			matching = i
		}
	}
	return matching
}

// AudioPositionForLanguage returns the position in info.Streams of
// the audio track in lang, or -1 when the media carries none. It is
// the one picker behind both playback's track selection and every
// frontend's selected/default stream badge, so the two never disagree.
func AudioPositionForLanguage(info core.MediaInfo, lang string) int {
	return audioLanguagePosition(info.Streams, lang)
}

// AudioStreamForLanguage returns the absolute stream index of the
// audio track in lang, or -1 when the media carries none.
func AudioStreamForLanguage(info core.MediaInfo, lang string) int {
	if pos := audioLanguagePosition(info.Streams, lang); pos >= 0 {
		return info.Streams[pos].Index
	}
	return -1
}

// MarkDefaultAudioLanguage returns a copy of info whose default audio
// track is the one in lang, so a client given this version's streams
// starts on that language. It returns info unchanged when no audio
// stream is in lang. The input is never mutated, so a shared probe
// keeps the file's own default flags.
func MarkDefaultAudioLanguage(info core.MediaInfo, lang string) core.MediaInfo {
	pos := audioLanguagePosition(info.Streams, lang)
	if pos < 0 {
		return info
	}
	out := core.CloneMediaInfo(info)
	for i := range out.Streams {
		if out.Streams[i].Type == "audio" {
			out.Streams[i].Default = i == pos
		}
	}
	return out
}
