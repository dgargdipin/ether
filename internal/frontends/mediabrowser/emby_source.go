package mediabrowser

import (
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func (i *instance) embyMediaSourceDTO(source map[string]any, itemID string, media frontend.MediaInfo) {
	if path, ok := source["Path"].(string); ok && embyScopedDirectURL(path) {
		// Issued capability URLs authorize their own read and must not expose
		// the account credential in a query parameter. The same alias route
		// backs Emby's direct-stream URL.
		source["AddApiKeyToDirectStreamUrl"] = false
		source["DirectStreamUrl"] = embyRelativeStreamPath(path)
	}
	// Emby clients prefix the server address and /emby to TranscodingUrl as
	// they do to DirectStreamUrl; a mount prefix already on it doubled to
	// /emby/emby/... and the stream 404'd.
	if transcoding, ok := source["TranscodingUrl"].(string); ok && strings.HasPrefix(transcoding, "/") {
		source["TranscodingUrl"] = embyRelativeStreamPath(transcoding)
	}
	embySubtitleDelivery(source)
	if itemID != "" {
		source["ItemId"] = itemID
	}
	source["HasMixedProtocols"] = false
	if chapters, ok := source["Chapters"].([]any); ok {
		for n, raw := range chapters {
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if _, present := entry["ChapterIndex"]; !present {
				entry["ChapterIndex"] = n
			}
			if _, present := entry["MarkerType"]; !present {
				entry["MarkerType"] = "Chapter"
			}
		}
	}
	// Emby 4.10.2 publishes the earliest audio stream marked default, including
	// when the container marks more than one. An estimate is not a selection.
	delete(source, "DefaultAudioStreamIndex")
	if !media.Estimated {
		defaultIndex, found := 0, false
		for _, stream := range media.Streams {
			if stream.Type != "audio" {
				continue
			}
			isDefault := stream.Default
			if stream.DefaultDisposition != nil {
				isDefault = *stream.DefaultDisposition
			}
			if isDefault && (!found || stream.Index < defaultIndex) {
				defaultIndex, found = stream.Index, true
			}
		}
		if found {
			source["DefaultAudioStreamIndex"] = defaultIndex
		}
	}
	// Containers can hold audio alone; a video stream is required before
	// describing the source as video.
	if media.Estimated || media.Video() == nil {
		return
	}
	switch strings.ToLower(media.Container) {
	case "mp4", "m4v":
		source["MimeType"] = "video/mp4"
	case "mkv":
		source["MimeType"] = "video/x-matroska"
	case "webm":
		source["MimeType"] = "video/webm"
	}
}

func embyScopedDirectURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" {
		return false
	}
	if u.IsAbs() && ((u.Scheme != "http" && u.Scheme != "https") || u.Host == "") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) > 0 && strings.EqualFold(parts[0], "emby") {
		parts = parts[1:]
	}
	if len(parts) == 4 && parts[0] == "sessions" && parts[1] == "lazy" && parts[3] == "file" {
		return embySafeGrant(parts[2])
	}
	return len(parts) == 5 && parts[0] == "sessions" && parts[1] == "media" && parts[4] == "file" && embySafeGrant(parts[2]) && embySafeGrant(parts[3])
}

func embySafeGrant(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// embyRelativeStreamPath is the scoped media URL as a path under the Emby
// mount, as Emby Server sends DirectStreamUrl: Emby clients pass it through
// apiClient.getUrl, which prefixes the server address and /emby, so an
// absolute URL became /emby/https://... and playback failed.
func embyRelativeStreamPath(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	path := u.EscapedPath()
	if path == "" || strings.HasPrefix(raw, "//") {
		return raw
	}
	if len(path) > 5 && strings.EqualFold(path[:6], "/emby/") {
		path = path[5:]
	}
	if u.ForceQuery || u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	return path
}

// embySubtitleDelivery sets each subtitle track's delivery as Emby clients
// read it. A text track's DeliveryUrl loses the /emby mount prefix (clients
// add it through apiClient.getUrl). A track with no delivery method is one the
// player cannot draw itself (an image subtitle such as PGS outside direct
// play): "Encode", so Emby Web asks for it burned in when picked; without a
// method it treated the pick as done and showed nothing.
func embySubtitleDelivery(source map[string]any) {
	streams, ok := source["MediaStreams"].([]any)
	if !ok {
		return
	}
	for _, raw := range streams {
		dto, ok := raw.(map[string]any)
		if !ok || dto["Type"] != "Subtitle" {
			continue
		}
		if u, ok := dto["DeliveryUrl"].(string); ok && strings.HasPrefix(u, "/") {
			dto["DeliveryUrl"] = embyRelativeStreamPath(u)
		}
		if method, _ := dto["DeliveryMethod"].(string); method == "" {
			if codec, _ := dto["Codec"].(string); codec == "" || frontend.IsTextSubtitle(codec) || codec == "lrc" {
				continue
			}
			dto["DeliveryMethod"] = "Encode"
		}
	}
}
