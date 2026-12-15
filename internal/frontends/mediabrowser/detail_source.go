package mediabrowser

import (
	"net/http"
	"net/url"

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
	audio := title.MBItemType == "Audio" || title.MBItemType == "AudioBook"
	for _, raw := range streams {
		stream := raw.(map[string]any)
		if stream["Type"] == "Video" {
			audio = false
			break
		}
		audio = audio || stream["Type"] == "Audio"
	}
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
		i.completeFileSource(r, source, detail.Title, defaultFilePath(source, detail.Title.Key, path))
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
