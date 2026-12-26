package transcode

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/trackmatch"
)

// matchReplacementStream finds the stream in info that best matches prev across
// release failovers and version switches:
//   - Protects main dialogue audio from accidentally swapping onto commentary
//     or audio-description tracks that share the same language tag (and fails
//     closed to nil when the replacement release contains only commentary/AD
//     audio tracks).
//   - Preserves intentionally selected commentary or audio-description roles,
//     failing closed to nil when the replacement release lacks a track with
//     that role so an intentional special role is never silently lost.
//   - Evaluates extended BCP-47 language rank (including stream title language
//     inference for "und"/"mul"/blank tags and regional/script refinements).
//   - Breaks audio ties by codec compatibility, channel-count proximity,
//     channel layout, and default disposition.
//   - Never invents subtitles the viewer did not pick, and keeps
//     full dialogue and partial subtitle choices distinct.
func matchReplacementStream(info core.MediaInfo, prev *core.StreamInfo, typ string) *core.StreamInfo {
	var first, def, firstMain, defMain *core.StreamInfo
	for i := range info.Streams {
		s := &info.Streams[i]
		if s.Type != typ || s.External {
			continue
		}
		if first == nil {
			first = s
		}
		if s.Default && def == nil {
			def = s
		}
		if typ == "audio" && trackmatch.AudioRole(*s) == langtag.RoleMain {
			if firstMain == nil {
				firstMain = s
			}
			if s.Default && defMain == nil {
				defMain = s
			}
		}
	}

	if prev == nil {
		if typ == "subtitle" {
			return nil
		}
		if pos := releasepolicy.AudioPositionForLanguage(info, info.PreferredAudioLanguage); pos >= 0 {
			return &info.Streams[pos]
		}
		if defMain != nil {
			return defMain
		}
		if firstMain != nil {
			return firstMain
		}
		if def != nil {
			return def
		}
		return first
	}

	match := trackmatch.Best(info.Streams, *prev, trackmatch.Options{Position: -1, EmbeddedOnly: true})
	if match.Position >= 0 {
		return &info.Streams[match.Position]
	}
	if typ == "subtitle" {
		return nil // never invent subtitles the user did not pick
	}
	// If the viewer intentionally selected a special role (commentary or audio
	// description) and no compatible track in that role exists in the replacement
	// release, fail closed rather than silently losing the selected role.
	if trackmatch.AudioRole(*prev) != langtag.RoleMain {
		return nil
	}
	if pos := releasepolicy.AudioPositionForLanguage(info, info.PreferredAudioLanguage); pos >= 0 &&
		trackmatch.AudioRole(info.Streams[pos]) == langtag.RoleMain {
		return &info.Streams[pos]
	}
	// For main dialogue, fall back only to a main-dialogue default/first track,
	// never to commentary or audio description.
	if defMain != nil {
		return defMain
	}
	return firstMain
}

// CheckStalledInputTracks requires a real match for each selected track before
// recovering a stalled revision-pinned encoder. Normal automatic replacement
// can fall back to a different main audio track; a pinned selection cannot.
func (s *Session) CheckStalledInputTracks(info core.MediaInfo) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	type selectedTrack struct {
		index int
		kind  string
	}
	tracks := []selectedTrack{
		{s.audioMatchBaseDecision().AudioStream, "audio"},
		{s.decision.SubtitleStream, "subtitle"},
	}
	if s.softSubtitleStream != nil {
		tracks = append(tracks, selectedTrack{s.softSubtitleInputIndex, "subtitle"})
	}
	for _, track := range tracks {
		if track.index < 0 {
			continue
		}
		prev := findStream(s.info, track.index, track.kind)
		if info.Estimated || prev == nil || trackmatch.Best(info.Streams, *prev, trackmatch.Options{Position: -1, EmbeddedOnly: true}).Position < 0 {
			return core.ErrNotAvailable
		}
	}
	return nil
}
