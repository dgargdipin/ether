package mediabrowser

import (
	"context"
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// jellyfinMediaSourceDTO adds MediaSourceInfo fields Jellyfin always serializes.
// VideoType is withheld for estimates, audio-only sources and live streams.
func (i *instance) jellyfinMediaSourceDTO(source map[string]any, media frontend.MediaInfo, live bool) {
	source["UseMostCompatibleTranscodingProfile"] = false
	if !media.Estimated {
		jellyfinDefaultStreamIndexes(source, media)
	}
	if live || media.Estimated || media.Video() == nil {
		return
	}
	source["VideoType"] = "VideoFile"
}

// viewerStreamDefaults publishes the viewer's selected audio on item detail.
// Clients can send the detail's index back as an explicit playback choice.
// Jellyfin also publishes the viewer's subtitle selection there.
func (i *instance) viewerStreamDefaults(r *http.Request, v *frontend.Viewer, key frontend.RatingKey, original string, source map[string]any, media frontend.MediaInfo) {
	if selection, ok := i.selectViewerStreams(r, v, key, original, media); ok {
		i.applyViewerStreams(source, media, selection)
	}
}

// viewerStreamChoice is a selectViewerStreams result read ahead of the
// source it applies to.
type viewerStreamChoice struct {
	selection frontend.PlaybackPreferenceSelection
	ok        bool
}

// selectViewerStreams reads the viewer's track selection for media: the
// read half of viewerStreamDefaults. It changes nothing, so it can run
// ahead of the source it is applied to. ok is false when nothing applies.
func (i *instance) selectViewerStreams(r *http.Request, v *frontend.Viewer, key frontend.RatingKey, original string, media frontend.MediaInfo) (frontend.PlaybackPreferenceSelection, bool) {
	if (i.protocol != "jellyfin" && i.protocol != "emby") || i.host.TrackPreferences == nil || r == nil || v == nil || media.Estimated || len(media.Streams) == 0 {
		return frontend.PlaybackPreferenceSelection{}, false
	}
	var selection frontend.PlaybackPreferenceSelection
	var applied bool
	var err error
	type scopedSelector interface {
		SelectScoped(context.Context, int64, frontend.RatingKey, frontend.MediaInfo, string, frontend.PlaybackPreferenceScope) (frontend.PlaybackPreferenceSelection, bool, error)
	}
	if scoped, ok := i.host.TrackPreferences.(scopedSelector); ok {
		dev := device(r)
		selection, applied, err = scoped.SelectScoped(r.Context(), v.ID, key, media, original, frontend.PlaybackPreferenceScope{Device: dev.ID})
	}
	if err == nil && !applied {
		selection, err = i.host.TrackPreferences.Select(r.Context(), v.ID, key, media, original)
	}
	if err != nil {
		return frontend.PlaybackPreferenceSelection{}, false
	}
	return selection, true
}

// applyViewerStreams is the write half of viewerStreamDefaults.
func (i *instance) applyViewerStreams(source map[string]any, media frontend.MediaInfo, selection frontend.PlaybackPreferenceSelection) {
	if selection.Audio >= 0 && selection.Audio < len(media.Streams) && media.Streams[selection.Audio].Type == "audio" {
		source["DefaultAudioStreamIndex"] = media.Streams[selection.Audio].Index
	}
	if i.protocol != "jellyfin" {
		return
	}
	if selection.Subtitle >= 0 && selection.Subtitle < len(media.Streams) && media.Streams[selection.Subtitle].Type == "subtitle" {
		source["DefaultSubtitleStreamIndex"] = media.Streams[selection.Subtitle].Index
		return
	}
	for _, stream := range media.Streams {
		if stream.Type == "subtitle" {
			source["DefaultSubtitleStreamIndex"] = -1
			return
		}
	}
}

func applyPreferredAudio(source map[string]any, index *int) {
	if index != nil {
		source["DefaultAudioStreamIndex"] = *index
	}
}

// applyLanguageVersionAudioDefault points a per-language version's
// DefaultAudioStreamIndex at its own language's track, ahead of the
// container's flags and the viewer's general rules. Versions whose
// selector is not a per-language slot are untouched.
func applyLanguageVersionAudioDefault(source map[string]any, media frontend.MediaInfo, selector string) {
	if media.Estimated {
		return
	}
	lang := frontend.VersionSlotLanguage(selector)
	if lang == "" {
		return
	}
	if pos := frontend.AudioPositionForLanguage(media, lang); pos >= 0 {
		source["DefaultAudioStreamIndex"] = media.Streams[pos].Index
	}
}

// jellyfinDefaultStreamIndexes follows Jellyfin when the container does not
// mark a default: the first audio stream, and -1 for subtitles so none is
// selected. A marked default wins, and the earliest mark wins when several
// streams are marked.
func jellyfinDefaultStreamIndexes(source map[string]any, media frontend.MediaInfo) {
	audioIndex, haveAudio, audioDefault := 0, false, false
	subtitleIndex, subtitleDefault, subtitleCount := 0, false, 0
	for _, stream := range media.Streams {
		selected := stream.Default
		if stream.DefaultDisposition != nil {
			selected = *stream.DefaultDisposition
		}
		switch stream.Type {
		case "audio":
			if !haveAudio {
				audioIndex = stream.Index
				haveAudio = true
			}
			if selected && !audioDefault {
				audioIndex = stream.Index
				audioDefault = true
			}
		case "subtitle":
			subtitleCount++
			if selected && !subtitleDefault {
				subtitleIndex = stream.Index
				subtitleDefault = true
			}
		}
	}
	if haveAudio {
		source["DefaultAudioStreamIndex"] = audioIndex
	}
	if subtitleDefault {
		source["DefaultSubtitleStreamIndex"] = subtitleIndex
	} else if subtitleCount > 0 {
		source["DefaultSubtitleStreamIndex"] = -1
	}
}

// applyPlannedStreamIndexes publishes the stream playback actually selected.
// The container default flag is not that choice: a default-flagged dub must
// not stay selected after the language chain picked another track.
// subtitleStream is plan.SubtitleStream(), which preserves a side-rendered text
// track even when decision.SubtitleStream was cleared to avoid burning it in.
func applyPlannedStreamIndexes(source map[string]any, media frontend.MediaInfo, decision frontend.Decision, subtitleStream int) {
	if decision.AudioStream >= 0 {
		source["DefaultAudioStreamIndex"] = decision.AudioStream
	}
	if subtitleStream >= 0 {
		source["DefaultSubtitleStreamIndex"] = subtitleStream
		return
	}
	for _, stream := range media.Streams {
		if stream.Type == "subtitle" {
			source["DefaultSubtitleStreamIndex"] = -1
			return
		}
	}
}

// jellyfinResumeSubtitle records the lab viewer's in-progress choice. Jellyfin
// stores -1 on a partially watched item when no subtitle stream is selected,
// and omits the field once the item is unplayed or finished.
func jellyfinResumeSubtitle(item map[string]any) {
	data, _ := item["UserData"].(map[string]any)
	if data == nil {
		return
	}
	if played, _ := data["Played"].(bool); played {
		return
	}
	ticks, ok := data["PlaybackPositionTicks"].(int64)
	if !ok {
		if wide, wideOK := data["PlaybackPositionTicks"].(float64); wideOK {
			ticks, ok = int64(wide), wide != 0
		}
	}
	if !ok || ticks <= 0 {
		return
	}
	sources, _ := item["MediaSources"].([]any)
	for _, source := range sources {
		dto, ok := source.(map[string]any)
		if !ok {
			continue
		}
		if _, exists := dto["DefaultSubtitleStreamIndex"]; !exists {
			dto["DefaultSubtitleStreamIndex"] = -1
		}
	}
}
