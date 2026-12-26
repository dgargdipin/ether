package frontend

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/langtag"
)

const maxEstimatedAudioLanguages = 32

// EstimatedAudioLanguages returns the distinct audio languages an unprobed
// version is known to carry, as comma-separated canonical BCP 47 tags in the
// estimate's order. It is empty for probed media and for unlabelled estimates.
func EstimatedAudioLanguages(info MediaInfo) string {
	if !info.Estimated {
		return ""
	}
	var out []string
	for _, stream := range info.Streams {
		if stream.Type != "audio" {
			continue
		}
		tag := langtag.CanonicalBCP47(stream.Language)
		if tag == "" {
			tag = langtag.CanonicalBCP47(stream.ImplicitLanguage)
		}
		if tag == "" || slices.Contains(out, tag) {
			continue
		}
		if out = append(out, tag); len(out) == maxEstimatedAudioLanguages {
			break
		}
	}
	return strings.Join(out, ",")
}

// HideEstimatedAudioTracks reports whether the audio rows would present
// release-level hints as container track identities. An anonymous, single
// codec placeholder is useful for client compatibility. Language and track
// order require a probe, so a guessed track list stays off the wire.
func HideEstimatedAudioTracks(info MediaInfo) bool {
	if !info.Estimated {
		return false
	}
	seenAudio := false
	for _, stream := range info.Streams {
		if stream.Type != "audio" {
			continue
		}
		if seenAudio || stream.Language != "" || stream.ImplicitLanguage != "" || stream.Title != "" {
			return true
		}
		seenAudio = true
	}
	return false
}
