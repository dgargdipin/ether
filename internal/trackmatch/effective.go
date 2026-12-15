package trackmatch

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
)

// EffectiveTrack describes the language and purpose a viewer can expect
// from a stream. Languages are canonical BCP-47 tags in evidence order.
type EffectiveTrack struct {
	Languages []string
	Partial   bool
	SDH       bool
	Role      string
}

// Describe combines container metadata with evidence from the track title.
func Describe(stream core.StreamInfo) EffectiveTrack {
	return EffectiveTrack{
		Languages: langtag.EffectiveLanguages(stream.Language, stream.Title),
		Partial:   Partial(stream),
		SDH:       SDH(stream),
		Role:      AudioRole(stream),
	}
}

// Language returns the most specific language supported by the track evidence.
func (track EffectiveTrack) Language() string {
	if len(track.Languages) > 0 {
		return track.Languages[0]
	}
	return ""
}

// LanguageRank returns the best match for a viewer's language preference.
func (track EffectiveTrack) LanguageRank(want string) int {
	best := 0
	for _, candidate := range track.Languages {
		best = max(best, langtag.MatchRank(want, candidate))
	}
	return best
}

// Partial reports forced or signs-only subtitles.
func Partial(stream core.StreamInfo) bool {
	return stream.Forced || (stream.Type == "subtitle" &&
		((stream.ForcedDisposition != nil && *stream.ForcedDisposition) || langtag.ForcedSubtitleTitle(stream.Title)))
}

// SDH reports positive hearing-impaired disposition or title evidence.
func SDH(stream core.StreamInfo) bool {
	if stream.HearingImpaired != nil && *stream.HearingImpaired {
		return true
	}
	title := strings.ToLower(strings.TrimSpace(stream.Title))
	return strings.Contains(title, "sdh") || strings.Contains(title, "hearing impaired") ||
		strings.Contains(title, "[cc]") || title == "cc"
}
