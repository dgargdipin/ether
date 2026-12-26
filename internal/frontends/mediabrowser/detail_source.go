package mediabrowser

import (
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/libpath"
)

// completeFileSource fills in the wire description of a VOD source from the
// facts already on hand. These estimates are for browsing only. The broker
// still discovers the actual representation and track indexes on playback.
func (i *instance) completeFileSource(r *http.Request, source map[string]any, title frontend.Title, itemPath string) {
	id, _ := source["Id"].(string)
	streams, _ := source["MediaStreams"].([]any)
	audio := audioSource(source, title)
	container, _ := source["Container"].(string)
	if container == "" {
		if audio {
			container = "mp4"
		} else {
			container = "mkv"
		}
		source["Container"] = container
	}
	if len(streams) == 0 {
		tracks := []frontend.StreamInfo{{Type: "audio", Codec: "aac", Channels: 2}}
		if !audio {
			tracks = []frontend.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264"},
				{Index: 1, Type: "audio", Codec: "aac", Channels: 2},
			}
		}
		source["MediaStreams"] = i.mediaStreams(tracks)
	}
	if path, _ := source["Path"].(string); path != "" {
		return
	}
	if itemPath == "" && id == ids.RatingKeyGUID(title.Key) && !audio {
		itemPath = defaultDisplayFile(title, container)
	}
	if itemPath != "" {
		source["Path"] = itemPath
		if _, transcoding := source["TranscodingUrl"]; !transcoding {
			source["Protocol"] = "File"
			source["IsRemote"] = false
		}
		return
	}
	source["Path"] = staticSourcePath(r, title.Key, id, audio)
	if id != ids.RatingKeyGUID(title.Key) {
		source["Protocol"], source["IsRemote"] = "Http", true
	} else {
		// Preserve the explicit static-play offer for clients that use
		// the File protocol marker to select this authenticated route.
		setMissing(source, "Protocol", "Http")
		setMissing(source, "IsRemote", true)
	}
}

// audioSource reports whether a source plays as audio: its streams hold audio
// and no video, or the item is a declared track or audiobook without video.
func audioSource(source map[string]any, title frontend.Title) bool {
	streams, _ := source["MediaStreams"].([]any)
	audio := title.MBItemType == "Audio" || title.MBItemType == "AudioBook"
	for _, raw := range streams {
		stream := raw.(map[string]any)
		if stream["Type"] == "Video" {
			return false
		}
		audio = audio || stream["Type"] == "Audio"
	}
	return audio
}

// nameLazyDefaultSource names the file of a default source whose Path holds
// its lazy stream link. Infuse and Moonfin show the last part of Path as the
// file name. PlaybackInfo issues its own link.
func nameLazyDefaultSource(source map[string]any, title frontend.Title, itemPath string) {
	link, _ := source["Path"].(string)
	if source["Id"] != ids.RatingKeyGUID(title.Key) || !strings.Contains(link, "/sessions/lazy/") || audioSource(source, title) {
		return
	}
	if itemPath == "" {
		container, _ := source["Container"].(string)
		itemPath = defaultDisplayFile(title, container)
	}
	if itemPath == "" {
		return
	}
	source["Path"] = itemPath
	if _, transcoding := source["TranscodingUrl"]; !transcoding {
		source["Protocol"] = "File"
		source["IsRemote"] = false
	}
}

// versionDisplayFile describes a source that has no delivery URL of its own.
// The default source can still carry an authorized WebDAV path.
func versionDisplayFile(source map[string]any, title frontend.Title, label string, media frontend.MediaInfo, used map[string]bool) {
	if path, _ := source["Path"].(string); path != "" {
		return
	}
	if mbDeclaredNonVideo(title) || (title.Type != "movie" && title.Type != "episode") || media.AudioOnly() {
		return
	}
	ext := libpath.MediaExtension(media.Container, false)
	file := libpath.MediaFile(&title, "", label, ext)
	source["Path"] = libpath.DistinctMediaFile(file, used)
	if _, transcoding := source["TranscodingUrl"]; !transcoding {
		source["Protocol"] = "File"
		source["IsRemote"] = false
	}
}

// defaultDisplayFile names the default source of a movie or episode outside
// the WebDAV index. Infuse and Moonfin show the last part of Path as the file
// name. Playback still uses the authenticated stream route.
func defaultDisplayFile(title frontend.Title, container string) string {
	if mbDeclaredNonVideo(title) || (title.Type != "movie" && title.Type != "episode") {
		return ""
	}
	return libpath.MediaFile(&title, "", "", libpath.MediaExtension(container, false))
}

// versionDisplayFiles reserves the default source's visible and fallback paths.
func versionDisplayFiles(title frontend.Title, auto map[string]any) map[string]bool {
	container, _ := auto["Container"].(string)
	used := map[string]bool{libpath.MediaFile(&title, "", "", libpath.MediaExtension(container, false)): true}
	if path, _ := auto["Path"].(string); path != "" {
		used[path] = true
	}
	return used
}

// This is an authenticated server route, with a scoped source id for a
// version. No upstream path or account credential is included.
func staticSourcePath(r *http.Request, key frontend.RatingKey, sourceID string, audio bool) string {
	id := sourceID
	if key != 0 {
		id = ids.RatingKeyGUID(key)
	}
	prefix := ""
	if r != nil {
		prefix, _ = r.Context().Value(prefixKey{}).(string)
	}
	route := "/Videos/"
	if audio {
		route = "/Audio/"
	}
	path := prefix + route + id + "/stream?Static=true"
	if sourceID != id && sourceID != "" {
		path += "&MediaSourceId=" + url.QueryEscape(sourceID)
	}
	return path
}

// defaultFilePath binds the indexed WebDAV path to the default source.
func defaultFilePath(source map[string]any, key frontend.RatingKey, path string) string {
	if source["Id"] == ids.RatingKeyGUID(key) {
		return path
	}
	return ""
}

// Warm only the source this page opens. Other rows are choices, and browse
// estimates cannot identify a file to match with a provider subtitle.
func (i *instance) warmListedSourceTracks(r *http.Request, scope frontend.VersionScope, d *frontend.ItemDetail, releaseID string) {
	for n, version := range d.Versions {
		if releaseID == "" {
			if n != 0 || (len(d.Versions) > 1 && !frontend.IsAutoVersionSelector(version.ID)) {
				return
			}
		} else if version.ID != releaseID && version.ReleaseID != releaseID {
			continue
		}
		if streams := i.warmSourceTracks(r, scope, d, version.Media, version.ReleaseID, version.Display.ReleaseName, "", version.ETag); streams != nil {
			d.Versions = slices.Clone(d.Versions)
			d.Versions[n].Media.Streams = streams
		}
		return
	}
}

func (i *instance) warmRankedSourceTracks(r *http.Request, scope frontend.VersionScope, d *frontend.ItemDetail, variants []frontend.ReleaseVariant, releaseID string) {
	for n, variant := range variants {
		if releaseID == "" && variant.Auto || releaseID != "" && !variant.Auto &&
			(variant.ID == releaseID || variant.Release.ID == releaseID) {
			if streams := i.warmSourceTracks(r, scope, d, variant.PlaybackFacts(), variant.Release.ID, frontend.ReleaseDisplayName(variant.Release), variant.Release.GUID, ""); streams != nil && !variant.Info.ExternalProbe {
				variants[n].Info.Streams = streams
			}
			return
		}
	}
}

// warmSourceTracks returns the copy's tracks with the subtitles already
// downloaded for it, numbered as playback numbers them, or nil without any.
func (i *instance) warmSourceTracks(r *http.Request, scope frontend.VersionScope, d *frontend.ItemDetail, media frontend.MediaInfo, id, name, guid, revision string) []frontend.StreamInfo {
	if i.host.Subtitles == nil || r.Method != http.MethodGet || (d.Title.Type != "movie" && d.Title.Type != "episode") ||
		d.Unavailable != nil || (d.CanPlay != nil && !*d.CanPlay) || media.Estimated || media.StreamListIncomplete || media.Video() == nil ||
		name == "" || (revision == "" && (id == "" || strings.HasPrefix(id, frontend.VersionSelectorPrefix))) {
		return nil
	}
	// The shared projector can search while the page is open. The actual
	// play session publishes a match with its own authorized URL.
	info := frontend.ProjectSourceTracks(i.identityContext(r), i.host.Subtitles, frontend.SourceTrackRequest{
		Access: frontend.SessionAccess{Viewer: scope.Viewer, Device: scope.Device, Protocol: scope.Protocol},
		Title:  &d.Title, Media: media, ReleaseID: id, ReleaseName: name, ReleaseGUID: guid, SourceRevision: revision,
	})
	streams := slices.DeleteFunc(slices.Clone(info.Streams), func(st frontend.StreamInfo) bool {
		return frontend.IsPreparedSourceTrack(st.ExternalURL)
	})
	if len(streams) == len(media.Streams) {
		return nil
	}
	return streams
}

// completeDetailSources keeps the item-level tracks aligned with its default
// source. Other versions keep their own estimates and probed metadata.
func (i *instance) completeDetailSources(r *http.Request, dto map[string]any, detail frontend.ItemDetail, sources []any) {
	path, _ := dto["Path"].(string)
	for n, raw := range sources {
		source := raw.(map[string]any)
		if n == 0 && len(detail.Tracks) > 0 && (!hasMediaStreams(source) || (!detail.TracksEstimated && source["SupportsProbing"] != true)) {
			source["MediaStreams"] = i.mediaStreams(publishedMediaStreams(frontend.MediaInfo{
				Streams: detail.Tracks, Estimated: detail.TracksEstimated,
			}))
		}
		filePath := defaultFilePath(source, detail.Title.Key, path)
		i.completeFileSource(r, source, detail.Title, filePath)
		nameLazyDefaultSource(source, detail.Title, filePath)
		if n == 0 {
			dto["MediaStreams"] = source["MediaStreams"]
			dto["Container"] = source["Container"]
			if source["SupportsProbing"] == true {
				if ticks, _ := source["RunTimeTicks"].(int64); ticks > 0 {
					dto["RunTimeTicks"] = ticks
				}
			}
			setMissing(dto, "Path", source["Path"])
		}
	}
}
