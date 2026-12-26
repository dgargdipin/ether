package vela

import (
	"context"
	"log/slog"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/language"
)

func logBitmapSubtitleDelivery(ctx context.Context, id string, generation uint64, media frontend.MediaInfo, c client, path, plan object) {
	if !slog.Default().Enabled(ctx, slog.LevelDebug) {
		return
	}
	for _, track := range media.Streams {
		if track.Type != "subtitle" || frontend.ImageSubtitleWindowFormat(track.Codec) == "" {
			continue
		}
		trackID := strconv.Itoa(track.Index)
		delivery := subtitleDelivery(plan, trackID)
		slog.DebugContext(ctx, "Vela bitmap subtitle delivery", "session", id,
			"sourceGeneration", generation, "transport", path["transport"],
			"timelineOriginSeconds", path["timelineOriginSeconds"], "track", track.Index,
			"format", frontend.ImageSubtitleWindowFormat(track.Codec), "selected", plan["selectedSubtitleTrackId"] == trackID,
			"windowsExplicit", c.ImageSubtitleWindowFormats != nil, "windowCapability", c.imageSubtitleWindow(track) != "",
			"delivery", delivery["kind"], "deliveryFormat", delivery["format"])
	}
}

// playbackTracks preserves source stream identities across output generations.
// Only the selected audio's delivery facts change; another track never inherits
// the previous encoder's codec or channel count.
func (i *instance) playbackTracks(ctx context.Context, access frontend.SessionAccess, id string, media frontend.MediaInfo, d frontend.Decision, selectedSubtitle int, original bool, c client, canBurn bool) ([]object, []object, string, any) {
	audio, subs := []object{}, []object{}
	selectedAudio := ""
	var selectedSub any
	var subReqs []frontend.SubtitleURLRequest
	for _, track := range media.Streams {
		if track.Type != "subtitle" {
			continue
		}
		if format := c.imageSubtitleWindow(track); format != "" {
			subReqs = append(subReqs, frontend.SubtitleURLRequest{Index: track.Index, Format: format})
		} else if frontend.IsTextSubtitle(track.Codec) && (track.External || !original || !supportsEmbeddedSubtitle(track.Codec, c.SubtitleFormats)) {
			subReqs = append(subReqs, frontend.SubtitleURLRequest{Index: track.Index, Format: "vtt"})
		}
	}
	subtitleURLs := map[int]string{}
	if len(subReqs) > 0 {
		var urls []string
		if batch, ok := i.host.Sessions.(frontend.SubtitleURLBatch); ok {
			if got, err := batch.SubtitleURLs(ctx, access, id, subReqs); err == nil && len(got) == len(subReqs) {
				urls = got
			}
		}
		if urls == nil {
			urls = make([]string, len(subReqs))
			for idx, req := range subReqs {
				if u, err := i.host.Sessions.SubtitleURL(ctx, access, id, req.Index, req.Format); err == nil {
					urls[idx] = u
				}
			}
		}
		for idx, req := range subReqs {
			if urls[idx] != "" {
				subtitleURLs[req.Index] = urls[idx]
			}
		}
	}
	hideAudio := frontend.HideEstimatedAudioTracks(media)
	for _, track := range media.Streams {
		if hideAudio && track.Type == "audio" {
			continue
		}
		if track.Type != "audio" && track.Type != "subtitle" {
			continue
		}
		t := sourceTrack(track)
		if track.Type == "audio" {
			if track.Index == d.AudioStream {
				selectedAudio = t["id"].(string)
				if !d.AudioCopy && d.AudioCodec != "" {
					t["codec"] = d.AudioCodec
					delete(t, "channels")
				}
			}
			audio = append(audio, t)
			continue
		}
		imageFormat := c.imageSubtitleWindow(track)
		switch {
		case !original && d.BurnSubtitles && d.SubtitleStream == track.Index && frontend.IsImageSubtitle(track.Codec):
			delivery := object{"kind": "burn-in"}
			if imageFormat != "" && subtitleURLs[track.Index] != "" {
				delivery["canRenderExternally"] = true
			}
			t["delivery"] = delivery
		case imageFormat != "" && subtitleURLs[track.Index] != "":
			delivery := object{"kind": "external", "format": imageFormat, "url": subtitleURLs[track.Index]}
			if canBurn {
				delivery["canBurnIn"] = true
			}
			t["delivery"] = delivery
		case original && !track.External && (supportsEmbeddedSubtitle(track.Codec, c.SubtitleFormats) ||
			((c.ImageSubtitleWindowFormats == nil || frontend.ImageSubtitleWindowFormat(track.Codec) != "") &&
				frontend.SupportsEmbeddedImageSubtitle(track, c.SubtitleFormats))):
			t["delivery"] = object{"kind": "embedded"}
		case frontend.IsImageSubtitle(track.Codec):
			if !canBurn {
				continue
			}
			t["delivery"] = object{"kind": "burn-in"}
		case frontend.IsTextSubtitle(track.Codec):
			url := subtitleURLs[track.Index]
			if url == "" {
				continue
			}
			if original && strings.Contains(url, "ether_window=1") {
				// No active playback tee exists for the original. Offer this
				// track after HLS activates, rather than claiming burn-in or
				// exposing an unusable cue window.
				continue
			}
			format := "webvtt"
			if strings.Contains(url, "ether_window=1") {
				format = "webvtt-window"
			}
			t["codec"], t["url"] = "webvtt", url
			t["delivery"] = object{"kind": "external", "format": format, "url": url}
		default:
			continue
		}
		subs = append(subs, t)
		if track.Index == selectedSubtitle {
			selectedSub = t["id"]
		}
	}
	return audio, subs, selectedAudio, selectedSub
}

func supportsEmbeddedSubtitle(codec string, formats []string) bool {
	codec = strings.ToLower(codec)
	if codec == "subrip" {
		codec = "srt"
	}
	for _, format := range formats {
		format = strings.ToLower(format)
		if format == "subrip" {
			format = "srt"
		}
		if format == codec {
			return true
		}
	}
	return false
}

func (c client) imageSubtitleWindow(track frontend.StreamInfo) string {
	format := frontend.ImageSubtitleWindowFormat(track.Codec)
	if track.External || format == "" {
		return ""
	}
	for _, declared := range c.ImageSubtitleWindowFormats {
		if declared == format {
			return format
		}
	}
	return ""
}

func (c client) usesEmbeddedSubtitles(path object) bool {
	return path["transport"] == "file" && (path["original"] == true || path["kind"] == "direct")
}

// Embedded track changes on the original file are local to the player.
// Carry the current bitmap selection when opening a converted path.
func (s *playSession) selectedEmbeddedImageSubtitle(path object) *int {
	if !s.client.usesEmbeddedSubtitles(path) {
		return nil
	}
	id, _ := s.plan["selectedSubtitleTrackId"].(string)
	tracks, _ := s.plan["subtitleTracks"].([]object)
	for _, track := range tracks {
		if track["id"] != id {
			continue
		}
		delivery, _ := track["delivery"].(object)
		codec, _ := track["codec"].(string)
		index, _ := track["streamIndex"].(int)
		if delivery["kind"] == "embedded" && frontend.IsImageSubtitle(codec) &&
			(s.client.ImageSubtitleWindowFormats == nil || frontend.ImageSubtitleWindowFormat(codec) != "") {
			return &index
		}
	}
	return nil
}

func (s *playSession) selectedHLSImageSubtitle() (*int, bool) {
	id, _ := s.plan["selectedSubtitleTrackId"].(string)
	tracks, _ := s.plan["subtitleTracks"].([]object)
	for _, track := range tracks {
		index, ok := track["streamIndex"].(int)
		codec, _ := track["codec"].(string)
		if !ok || track["id"] != id || !frontend.IsImageSubtitle(codec) {
			continue
		}
		delivery, _ := track["delivery"].(object)
		switch delivery["kind"] {
		case "burn-in":
			return &index, true
		case "external":
			if delivery["format"] == "pgs" || delivery["format"] == "vobsub" {
				return &index, false
			}
		}
	}
	return nil, false
}

func subtitleDelivery(plan object, id string) object {
	tracks, _ := plan["subtitleTracks"].([]object)
	for _, track := range tracks {
		if track["id"] == id {
			delivery, _ := track["delivery"].(object)
			return delivery
		}
	}
	return nil
}

func sourceTrack(track frontend.StreamInfo) object {
	effective := frontend.DescribeTrack(track)
	code := track.Language
	if effective.Language() != "" && effective.Language() != language.Canonical(code) {
		code = effective.Language()
	}
	t := object{
		"id": strconv.Itoa(track.Index), "streamIndex": track.Index, "kind": track.Type,
		"language": code, "name": track.Title, "codec": track.Codec,
		"default": track.Default, "forced": effective.Partial,
	}
	if track.Type == "audio" {
		t["channels"] = track.Channels
	}
	if track.Type == "subtitle" && track.HearingImpaired != nil {
		t["hearingImpaired"] = *track.HearingImpaired
	}
	return t
}

// addVersionTracks describes the Auto pick's source tracks without creating
// a session or issuing subtitle delivery URLs.
func addVersionTracks(item object, variant frontend.ReleaseVariant) {
	if variant.Info.Estimated || variant.Info.StreamListIncomplete {
		return
	}
	var audio, subtitles []object
	for _, stream := range variant.Info.Streams {
		switch stream.Type {
		case "audio":
			track := sourceTrack(stream)
			audio = append(audio, track)
			if variant.PreferredAudioStream != nil && stream.Index == *variant.PreferredAudioStream {
				item["selectedAudioTrackId"] = track["id"]
			}
		case "subtitle":
			if stream.External {
				continue
			}
			track := sourceTrack(stream)
			subtitles = append(subtitles, track)
			if variant.PreferredSubtitleStream != nil && stream.Index == *variant.PreferredSubtitleStream {
				item["selectedSubtitleTrackId"] = track["id"]
			}
		}
	}
	if len(audio) > 0 {
		item["audioTracks"] = audio
	}
	if len(subtitles) > 0 {
		item["subtitleTracks"] = subtitles
	}
}

// Downloads only offer subtitles the client can read from the original bytes.
func offlineDownloadTracks(media frontend.MediaInfo, formats []string) ([]object, []object) {
	audio, subs := []object{}, []object{}
	hideAudio := frontend.HideEstimatedAudioTracks(media)
	for _, track := range media.Streams {
		switch {
		case track.Type == "audio" && !hideAudio:
			audio = append(audio, sourceTrack(track))
		case track.Type == "subtitle" && !track.External && supportsEmbeddedSubtitle(track.Codec, formats):
			t := sourceTrack(track)
			t["delivery"] = object{"kind": "embedded"}
			subs = append(subs, t)
		}
	}
	return audio, subs
}

func (i *instance) refreshTrackDelivery(ctx context.Context, access frontend.SessionAccess, id string, s *playSession) {
	if len(s.media.Streams) == 0 {
		return
	}
	paths, _ := s.plan["paths"].([]object)
	path := selectedPlaybackPath(s.plan, paths)
	original := s.client.usesEmbeddedSubtitles(path)
	d := frontend.Decision{AudioCopy: true, AudioStream: -1}
	if original {
		// The broker has no encoder decision when it serves the original file.
		if track, ok := s.plan["selectedAudioTrackId"].(string); ok {
			d.AudioStream, _ = strconv.Atoi(track)
		}
	} else {
		reader, ok := i.host.Sessions.(frontend.StreamDecisionReader)
		if !ok {
			return
		}
		var err error
		d, err = reader.StreamDecision(ctx, access, id)
		if err != nil {
			return
		}
	}
	selected := s.desiredSubtitleIndex()
	audio, subs, selectedAudio, selectedSub := i.playbackTracks(ctx, access, id, s.media, d, selected, original, s.client, s.canBurn)
	s.plan["audioTracks"], s.plan["subtitleTracks"] = audio, subs
	s.setSubtitleSelection(selected, selectedSub)
	if selectedAudio != "" {
		s.plan["selectedAudioTrackId"] = selectedAudio
	}
	if s.channelID == "" {
		i.setVideoLoudness(s.plan, s.item, s.media, d.AudioStream)
	}
	if original {
		return
	}
	kind := "remux"
	// A quality rung is always re-encoded, whatever the session's main
	// decision is.
	if d.Kind == frontend.DecisionTranscode || s.rungFor(path) != "" {
		kind = "transcode"
	}
	path["kind"], path["decisionReason"] = kind, d.Reason
}

// The desired index is source-local. Keep it when the current delivery path
// cannot offer it, so another path can restore the selection.
func (s *playSession) setSubtitleSelection(desired int, offered any) {
	s.unavailableSubtitleID = ""
	if desired >= 0 && offered == nil {
		s.unavailableSubtitleID = strconv.Itoa(desired)
	}
	s.plan["selectedSubtitleTrackId"] = offered
}

func (s *playSession) desiredSubtitleIndex() int {
	id := s.unavailableSubtitleID
	if id == "" {
		id, _ = s.plan["selectedSubtitleTrackId"].(string)
	}
	if index, err := strconv.Atoi(id); err == nil {
		return index
	}
	return -1
}
