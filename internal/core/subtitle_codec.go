package core

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/langtag"
)

// IsTextSubtitle reports whether a subtitle codec can be converted to
// WebVTT.
func IsTextSubtitle(codec string) bool {
	switch codec {
	case "subrip", "srt", "ass", "ssa", "webvtt", "mov_text", "text", "microdvd", "subviewer", "jacosub", "sami", "realtext", "stl", "ttml":
		return true
	}
	return false
}

// SubtitleCodecName normalizes names used by probes and client profiles.
func SubtitleCodecName(codec string) string {
	switch codec = strings.ToLower(strings.TrimSpace(codec)); codec {
	case "srt":
		return "subrip"
	case "vtt":
		return "webvtt"
	case "ssa":
		return "ass"
	case "tx3g":
		return "mov_text"
	case "pgssub", "hdmv_pgs_subtitle":
		return "pgs"
	case "dvdsub", "dvd_subtitle":
		return "vobsub"
	case "dvb_subtitle":
		return "dvbsub"
	case "cea_608":
		return "eia_608"
	default:
		return codec
	}
}

// MatchesSubtitleProfile checks the delivery format and the track's language
// and container against the scope of a client declaration.
func MatchesSubtitleProfile(p ClientSubtitleProfile, track StreamInfo, method, container string) bool {
	if !strings.EqualFold(strings.TrimSpace(p.Method), method) {
		return false
	}
	codec := SubtitleCodecName(track.Codec)
	if codec == "" || !slices.ContainsFunc(strings.Split(p.Format, ","), func(format string) bool {
		return SubtitleCodecName(format) == codec
	}) {
		return false
	}
	if p.Container != "" && !slices.ContainsFunc(strings.Split(p.Container, ","), func(value string) bool {
		return canonicalContainer(value) == canonicalContainer(container)
	}) {
		return false
	}
	if p.Language == "" {
		return true
	}
	language := langtag.CanonicalBCP47(track.Language)
	return language != "" && slices.ContainsFunc(strings.Split(p.Language, ","), func(value string) bool {
		want := langtag.CanonicalBCP47(value)
		return language == want || want != "" && strings.HasPrefix(language, want+"-")
	})
}
