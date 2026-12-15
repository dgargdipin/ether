// Package trackmatch compares tracks across playback sources.
package trackmatch

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
)

// Compatibility returns the language match rank and whether the tracks have
// incompatible types or roles. A zero rank with a compatible role lets callers
// decide whether a fallback in another language is appropriate.
func Compatibility(want, candidate core.StreamInfo) (confidence int, incompatible bool) {
	return compatibility(want, candidate, Describe(want), Describe(candidate))
}

func compatibility(want, candidate core.StreamInfo, from, to EffectiveTrack) (int, bool) {
	if want.Type != candidate.Type ||
		(want.Type == "audio" && from.Role != to.Role) ||
		(want.Type == "subtitle" && from.Partial != to.Partial) {
		return 0, true
	}
	best := 0
	for _, a := range from.identityLanguages() {
		for _, b := range to.identityLanguages() {
			best = max(best, langtag.MatchRank(a, b))
		}
	}
	if len(from.Languages) == 0 && len(to.Languages) == 0 &&
		strings.EqualFold(strings.TrimSpace(want.Language), strings.TrimSpace(candidate.Language)) {
		best = langtag.RankExact
	}
	return best, false
}

// A generic container tag retained for preference matching is weaker than
// its title refinement when comparing identities across sources.
func (track EffectiveTrack) identityLanguages() []string {
	if len(track.Languages) > 1 &&
		strings.HasPrefix(strings.ToLower(track.Languages[0]), track.Languages[len(track.Languages)-1]+"-") {
		return track.Languages[:len(track.Languages)-1]
	}
	return track.Languages
}

// AudioRole identifies main dialogue, commentary, and audio description.
func AudioRole(stream core.StreamInfo) string {
	return langtag.TrackRole(stream.Title, stream.Commentary, stream.VisualImpaired)
}

// Options controls which candidates the caller can use.
type Options struct {
	Position           int // Previous list position, or -1 when none is known.
	RequireUnknownSlot bool
	EmbeddedOnly       bool
	AllowAudioFallback bool
}

// Match describes a candidate's list position, media stream index and
// suitability for recovery. Quality is in [0, 1].
type Match struct {
	Position int
	Index    int
	Quality  float64
}

// Best finds the closest compatible stream. Language and subtitle purpose
// outrank format and slot, which only distinguish otherwise similar tracks.
func Best(streams []core.StreamInfo, want core.StreamInfo, opts Options) Match {
	best := Match{Position: -1, Index: -1}
	bestScore := -1
	from := Describe(want)
	for pos, track := range streams {
		if track.Type != want.Type || (opts.EmbeddedOnly && track.External) {
			continue
		}
		if want.Type == "subtitle" && want.ExternalURL != "" && track.External && track.ExternalURL == want.ExternalURL {
			return Match{Position: pos, Index: track.Index, Quality: 1}
		}
		to := Describe(track)
		rank, incompatible := compatibility(want, track, from, to)
		if incompatible || (rank == 0 && !(opts.AllowAudioFallback && want.Type == "audio")) {
			continue
		}
		if opts.RequireUnknownSlot && len(from.Languages) == 0 {
			if pos != opts.Position || (want.Type == "subtitle" && track.Index != want.Index) {
				continue
			}
			if want.Type == "audio" && (track.Codec != want.Codec || track.Channels != want.Channels ||
				track.Title != want.Title || track.Forced != want.Forced || track.External != want.External ||
				track.ExternalURL != want.ExternalURL) {
				continue
			}
		}

		score := rank * 2000
		fit := 0.0
		if rank > 0 {
			fit = 2.0 / 3
		}
		if (want.Type != "subtitle" || from.SDH == to.SDH) && !dispositionConflict(track.Dub, want.Dub) &&
			(want.Type != "audio" || !dispositionConflict(track.ForcedDisposition, want.ForcedDisposition)) {
			score += 500
			fit += 1.0 / 3
		}
		if want.Type == "subtitle" {
			if from.SDH == to.SDH {
				score += 600
			}
			if want.External == track.External {
				score += 100
			}
		} else {
			if want.Channels > 0 && track.Channels > 0 {
				score += max(0, 10-max(track.Channels-want.Channels, want.Channels-track.Channels)) * 15
			}
			if want.ChannelLayout != "" && want.ChannelLayout == track.ChannelLayout {
				score += 25
			}
		}
		if want.Codec != "" && normalizedCodec(want.Codec) == normalizedCodec(track.Codec) &&
			(want.Type != "audio" || from.Partial == to.Partial) {
			score += 250
		}
		if want.Title != "" && strings.EqualFold(strings.TrimSpace(want.Title), strings.TrimSpace(track.Title)) {
			score += 10
		}
		if track.Default {
			score += 2
		}
		if pos == opts.Position {
			score += 3
		}
		if score > bestScore {
			best, bestScore = Match{Position: pos, Index: track.Index, Quality: fit}, score
		}
	}
	return best
}

func dispositionConflict(a, b *bool) bool {
	return a != nil && b != nil && *a != *b
}

func normalizedCodec(codec string) string {
	codec = strings.ToLower(codec)
	if codec == "subrip" {
		return "srt"
	}
	return codec
}
