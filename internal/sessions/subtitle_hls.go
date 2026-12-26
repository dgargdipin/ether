package sessions

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/text/language"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// A native HLS player (AVPlayer, as Swiftfin and other Apple TV and iOS
// Jellyfin apps use it) declares WebVTT delivered by "Hls". It reads subtitles
// only as renditions of the HLS master and never fetches a sidecar
// DeliveryUrl, and a sidecar of an embedded track could only be served after
// the whole release had been read. Such a client gets each embedded SRT,
// WebVTT or ASS/SSA track as a WebVTT rendition that rides the same input
// read as the picture, as Plex's Apple clients do, so the cues around the
// playhead arrive with the video. ASS styling and positioning are dropped,
// as Jellyfin does when it delivers ASS to a WebVTT-by-HLS client: anime
// releases carry only ASS text tracks and otherwise had no subtitles.

type hlsTextSubtitles interface {
	HasTextSubtitle(int) bool
	ServeTextSubtitlePlaylist(http.ResponseWriter, *http.Request, int)
	ServeTextSubtitleSegment(http.ResponseWriter, *http.Request, int, int)
}

// hlsTextRenditionClient reports a Jellyfin client that takes WebVTT as HLS
// renditions in a server HLS stream. That is a client whose only text
// delivery is HLS, or one that asks for subtitles in the manifest
// (EnableSubtitlesInManifest) and lists a WebVTT Hls profile, as Jellyfin
// itself requires, even when it also lists External. A sidecar of an
// embedded track has to extract the whole track from the remote source
// first: Wholphin's subtitle in a transcode of a 16 GB debrid remux timed out
// (502) on every retry, while the rendition rides the input the encoder
// already reads. Direct play keeps its embedded and sidecar delivery.
func hlsTextRenditionClient(protocol string, caps core.ClientCaps) bool {
	if caps.HLSTextRenditions || hlsOnlyTextClient(protocol, caps) {
		return true
	}
	if protocol != "jellyfin" || caps.Profiles == nil {
		return false
	}
	manifest := false
	for _, t := range caps.Profiles.Transcoding {
		if t.SubtitlesInManifest && strings.EqualFold(t.Delivery, "hls") && (t.MediaType == "" || t.MediaType == "video") {
			manifest = true
		}
	}
	if !manifest {
		return false
	}
	for _, p := range caps.Profiles.Subtitles {
		switch strings.ToLower(p.Format) {
		case "vtt", "webvtt":
			if strings.EqualFold(p.Method, "hls") {
				return true
			}
		}
	}
	return false
}

// hlsOnlyTextClient is a Jellyfin client whose only way to show an embedded
// text track is an HLS rendition, so selecting one rules out direct play.
func hlsOnlyTextClient(protocol string, caps core.ClientCaps) bool {
	if protocol != "jellyfin" || caps.Profiles == nil {
		return false
	}
	for _, p := range caps.Profiles.Subtitles {
		switch strings.ToLower(p.Format) {
		case "vtt", "webvtt":
			if strings.EqualFold(p.Method, "hls") {
				return true
			}
			if strings.EqualFold(p.Method, "external") {
				return false
			}
		case "srt", "subrip":
			if strings.EqualFold(p.Method, "external") {
				return false
			}
		}
	}
	return false
}

// hlsTextTracks are the embedded text tracks such a client receives as HLS
// renditions.
func hlsTextTracks(protocol string, caps core.ClientCaps, info core.MediaInfo) []int {
	if !hlsTextRenditionClient(protocol, caps) {
		return nil
	}
	// Only a Jellyfin client whose sole text path is an HLS rendition gets
	// ASS converted. A client that takes renditions besides other paths
	// (HLSTextRenditions, Silo) has its own ASS delivery that keeps styling.
	convertASS := hlsOnlyTextClient(protocol, caps) && !clientRendersASS(caps)
	var tracks []int
	for _, track := range info.Streams {
		if track.Type != "subtitle" || track.External || !hlsTextCodec(track.Codec) {
			continue
		}
		if !convertASS && (track.Codec == "ass" || track.Codec == "ssa") {
			continue
		}
		tracks = append(tracks, track.Index)
	}
	return tracks
}

// clientRendersASS reports a client that declares ASS or SSA embedded: it
// draws the track with its styling from a direct-played file, so the track
// is not converted to a WebVTT rendition and selecting it keeps direct play.
// An External ASS profile does not count: PlaybackInfo offers text sidecars
// only as WebVTT, so that client never receives the ASS file, and leaving
// the track out of the renditions handed it a WebVTT sidecar that has to
// read the whole track first. Encode asks the server to burn it in and does
// not count either.
func clientRendersASS(caps core.ClientCaps) bool {
	if caps.Profiles == nil {
		return false
	}
	for _, p := range caps.Profiles.Subtitles {
		if !strings.EqualFold(p.Method, "embed") {
			continue
		}
		for _, format := range strings.Split(p.Format, ",") {
			switch strings.ToLower(strings.TrimSpace(format)) {
			case "ass", "ssa":
				return true
			}
		}
	}
	return false
}

func hlsTextCodec(codec string) bool {
	switch codec {
	case "subrip", "srt", "webvtt", "vtt", "ass", "ssa":
		return true
	}
	return false
}

// hlsStreamTextTracks selects renditions after HLS is chosen. A MediaBrowser
// profile that prefers an External file can still receive WebVTT in the HLS
// master; the profile's preferences for original-file playback stay intact.
func hlsStreamTextTracks(protocol string, caps core.ClientCaps, info core.MediaInfo) []int {
	if protocol != "jellyfin" && protocol != "emby" {
		return hlsTextTracks(protocol, caps, info)
	}
	if caps.Profiles != nil {
		for _, profile := range caps.Profiles.Subtitles {
			if profile.Format == progressiveSubtitleFormat && strings.EqualFold(profile.Method, "external") {
				// Ether's bundled Web player uses its own bounded cue reader.
				return hlsTextTracks(protocol, caps, info)
			}
		}
	}
	var tracks []int
	for _, track := range info.Streams {
		if track.Type == "subtitle" && !track.External && core.IsTextSubtitle(track.Codec) {
			tracks = append(tracks, track.Index)
		}
	}
	return tracks
}

// textSubtitleStreams are the tracks an HLS session tees from its input:
// the progressive web player's and the native HLS client's.
func textSubtitleStreams(protocol string, caps core.ClientCaps, info core.MediaInfo) []int {
	tracks := progressiveTextTracks(protocol, caps, info)
	for _, index := range hlsTextTracks(protocol, caps, info) {
		if !slices.Contains(tracks, index) {
			tracks = append(tracks, index)
		}
	}
	return tracks
}

// hlsTextRenditionURL is the rendition playlist of a track the session's HLS
// stream carries; ok is false when the track is not delivered that way.
func (b *Broker) hlsTextRenditionURL(s *brokerSession, info core.MediaInfo, index int) (string, bool) {
	if s.format != frontend.StreamHLS || !slices.Contains(hlsStreamTextTracks(string(s.public.Protocol), s.caps, info), index) {
		return "", false
	}
	if hs, ok := b.transcodeSession(s.public.ID); ok && hs != nil {
		source, ok := hs.(hlsTextSubtitles)
		if !ok || !source.HasTextSubtitle(index) {
			return "", false
		}
	}
	return fmt.Sprintf("/sessions/media/%s/%s/text-%d/index.m3u8", s.public.ID, s.grant, index), true
}

// textRenditionTags lists the session's text renditions for its master and
// the SUBTITLES attribute its variants reference them with.
func textRenditionTags(s *brokerSession, hs core.HLSSession, info core.MediaInfo) (string, string) {
	source, ok := hs.(hlsTextSubtitles)
	if !ok || s.format != frontend.StreamHLS {
		return "", ""
	}
	tracks := hlsStreamTextTracks(string(s.public.Protocol), s.caps, info)
	var tags strings.Builder
	streams := info.Streams
	if s.caps.HLSSelectTextAsEmbedded {
		// The app uses the source index as a list offset and then counts
		// embedded tracks in list order to find the Media3 group.
		streams = slices.Clone(streams)
		slices.SortStableFunc(streams, func(a, b core.StreamInfo) int { return cmp.Compare(a.Index, b.Index) })
	}
	type autoSelectKey struct {
		language string
		forced   bool
	}
	autoSelected := make(map[autoSelectKey]bool)
	if preferred, ok := subtitleStream(info, s.opts.SubtitleStream); ok &&
		slices.Contains(tracks, preferred.Index) && source.HasTextSubtitle(preferred.Index) {
		autoSelected[autoSelectKey{hlsSubtitleLanguage(preferred.Language), preferred.Forced}] = true
	}
	for _, track := range streams {
		if track.Type != "subtitle" || !slices.Contains(tracks, track.Index) || !source.HasTextSubtitle(track.Index) {
			continue
		}
		selected := "NO"
		if track.Index == s.opts.SubtitleStream {
			selected = "YES"
		}
		forced := "NO"
		if track.Forced {
			forced = "YES"
		}
		fmt.Fprintf(&tags, "#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"%s\",NAME=\"%s\",", frontend.HLSTextRenditionGroup, frontend.HLSTextRenditionName(track.Title, track.Language, track.Index))
		lang := hlsSubtitleLanguage(track.Language)
		if lang != "" {
			fmt.Fprintf(&tags, "LANGUAGE=\"%s\",", lang)
		}
		// Leave every track selectable. Only one rendition with the same
		// language and forced flag is eligible for automatic selection.
		key := autoSelectKey{lang, track.Forced}
		auto := "NO"
		if selected == "YES" || !autoSelected[key] {
			auto = "YES"
		}
		autoSelected[key] = true
		fmt.Fprintf(&tags, "DEFAULT=%s,AUTOSELECT=%s,FORCED=%s,URI=\"text-%d/index.m3u8\"\n", selected, auto, forced, track.Index)
	}
	if tags.Len() == 0 {
		return "", ""
	}
	return tags.String(), ",SUBTITLES=\"subs\""
}

func hlsSubtitleLanguage(value string) string {
	tag, err := language.Parse(strings.TrimSpace(value))
	if err != nil || tag == language.Und {
		return ""
	}
	return tag.String()
}

// serveTextRendition answers text-N/index.m3u8 and text-N/NNNNN.vtt.
func serveTextRendition(w http.ResponseWriter, r *http.Request, hs core.HLSSession, tail []string) bool {
	if len(tail) != 2 || !strings.HasPrefix(tail[0], "text-") {
		return false
	}
	index, err := strconv.Atoi(strings.TrimPrefix(tail[0], "text-"))
	source, ok := hs.(hlsTextSubtitles)
	if err != nil || index < 0 || !ok || !source.HasTextSubtitle(index) {
		http.NotFound(w, r)
		return true
	}
	if tail[1] == "index.m3u8" {
		source.ServeTextSubtitlePlaylist(w, r, index)
		return true
	}
	if base, found := strings.CutSuffix(tail[1], ".vtt"); found {
		if n, err := strconv.Atoi(base); err == nil && n >= 0 {
			source.ServeTextSubtitleSegment(w, r, index, n)
			return true
		}
	}
	http.NotFound(w, r)
	return true
}
