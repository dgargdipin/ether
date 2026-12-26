package diagnostics

import "strings"

type playbackRoute uint8

const (
	otherRoute playbackRoute = iota
	decisionRoute
	manifestStartRoute
	httpStartRoute
	documentRoute
	mediaRoute
	initRoute
)

// playbackRouteFor describes the playback routes registered by Plex. Manifest
// routes take precedence over the content type, including for older clients
// served documents with a generic content type.
func playbackRouteFor(p string) playbackRoute {
	if strings.HasPrefix(p, "/library/parts/") {
		if strings.Contains(p, "/indexes/") {
			return otherRoute
		}
		return mediaRoute
	}
	root, rest, ok := strings.Cut(p, "/:/transcode/universal/")
	if !ok {
		return otherRoute
	}
	switch root {
	case "/video", "/music", "/audio", "/subtitles":
	default:
		return otherRoute
	}
	switch rest {
	case "decision":
		return decisionRoute
	case "start.m3u8", "start.mpd":
		return manifestStartRoute
	case "start", "start.mkv", "start.mp3", "start.aac", "start.m4a", "start.flac", "start.opus", "start.ogg", "start.wav", "start.mp4":
		return httpStartRoute
	}
	if strings.HasPrefix(rest, "session/") {
		switch {
		case strings.HasSuffix(rest, ".m3u8"), strings.HasSuffix(rest, ".mpd"):
			return documentRoute
		case strings.HasSuffix(rest, "/header"), strings.HasSuffix(rest, "/init.mp4"):
			return initRoute
		default:
			return mediaRoute
		}
	}
	return otherRoute
}

// ClassifyRequest maps a request to an observation. Media delivery requires a
// successful response with payload bytes and a media content type.
func ClassifyRequest(path string, status int, contentType string, bytesWritten int64) Kind {
	p := strings.ToLower(stripQuery(path))
	switch {
	case strings.Contains(p, "/player/proxy") || strings.HasSuffix(p, "/poll"):
		return KindPoll
	case strings.Contains(p, "/:/timeline") || strings.Contains(p, "/:/progress"):
		return KindTimelineReceived
	}
	switch route := playbackRouteFor(p); route {
	case decisionRoute:
		return KindPlaybackRequested
	case manifestStartRoute, documentRoute, httpStartRoute, mediaRoute, initRoute:
		if status != 200 && status != 206 {
			return KindMediaRequest
		}
		ct, _, _ := strings.Cut(contentType, ";")
		ct = strings.ToLower(strings.TrimSpace(ct))
		switch {
		case route == manifestStartRoute || route == documentRoute || manifestContentType(ct):
			return KindStreamRequested
		case route != initRoute && bytesWritten > 0 && mediaContentType(ct):
			return KindMediaBytes
		default:
			return KindMediaRequest
		}
	default:
		return KindDevice
	}
}

func manifestContentType(ct string) bool {
	switch ct {
	case "application/vnd.apple.mpegurl", "application/x-mpegurl", "application/mpegurl", "audio/mpegurl", "audio/x-mpegurl", "application/dash+xml":
		return true
	}
	return false
}

func mediaContentType(ct string) bool {
	return strings.HasPrefix(ct, "video/") || strings.HasPrefix(ct, "audio/") ||
		ct == "application/octet-stream" || ct == "application/mp4"
}

// ArtworkRequestPath recognizes Plex image endpoints without inspecting nested
// URLs or retaining their hosts, credentials, or response bytes.
func ArtworkRequestPath(route string) bool {
	p := strings.ToLower(stripQuery(route))
	if p == "/photo/:/transcode" {
		return true
	}
	var rest string
	for _, prefix := range []string{"/library/metadata/", "/library/collections/", "/playlists/"} {
		if strings.HasPrefix(p, prefix) {
			rest = strings.TrimPrefix(p, prefix)
			break
		}
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		return false
	}
	switch parts[1] {
	case "thumb", "art", "poster", "banner", "clearlogo", "logo", "background", "composite", "squareart", "discoveryposter", "person":
		return true
	}
	return false
}

// PlaybackRequestPath identifies Plex playback endpoints without looking at
// token/query contents. Used only for authenticated viewer-scoped diagnostics.
func PlaybackRequestPath(route string) bool {
	p := strings.ToLower(stripQuery(route))
	return strings.HasPrefix(p, "/library/parts/") ||
		strings.HasPrefix(p, "/video/:/transcode/universal/") ||
		strings.HasPrefix(p, "/music/:/transcode/universal/") ||
		strings.HasPrefix(p, "/audio/:/transcode/universal/") ||
		strings.HasPrefix(p, "/subtitles/:/transcode/universal/")
}

// PlaybackTrafficRoute projects playback paths onto fixed shapes safe to keep
// before the owner has identified a device. It never returns a path parameter.
func PlaybackTrafficRoute(protocol, route string) string {
	p := strings.ToLower(stripQuery(route))
	switch protocol {
	case "", "plex":
		if playbackRouteFor(p) != otherRoute && strings.HasPrefix(p, "/library/parts/") {
			return "/library/parts/*"
		}
		if PlaybackRequestPath(p) && !strings.HasPrefix(p, "/library/parts/") {
			root, _, _ := strings.Cut(p, "/:/transcode/universal/")
			return root + "/:/transcode/universal/*"
		}
	case "silo":
		if strings.HasPrefix(p, "/api/v2/playback/") {
			return "/api/v2/playback/*"
		}
		if strings.HasPrefix(p, "/api/v2/stream/") {
			return "/api/v2/stream/*"
		}
	case "vela":
		switch {
		case strings.HasPrefix(p, "/sessions/media/"):
			return "/sessions/media/*"
		case p == "/vela/v0/playback":
			return "/vela/v0/playback"
		case strings.HasPrefix(p, "/vela/v0/sessions/"):
			return "/vela/v0/sessions/*"
		case p == "/vela/v0/disc-sessions", strings.HasPrefix(p, "/vela/v0/disc-sessions/"):
			return "/vela/v0/disc-sessions"
		case strings.HasPrefix(p, "/vela/v0/titles/") && strings.HasSuffix(p, "/trailer-preview"):
			return "/vela/v0/titles/*/trailer-preview"
		}
	case "jellyfin", "emby":
		if strings.HasPrefix(p, "/items/") && strings.HasSuffix(p, "/playbackinfo") {
			return "/Items/*/PlaybackInfo"
		}
		if p == "/livestreams/open" {
			return "/LiveStreams/Open"
		}
		if strings.HasPrefix(p, "/videos/") {
			return "/Videos/*"
		}
		if strings.HasPrefix(p, "/audio/") {
			return "/Audio/*"
		}
		if p == "/sessions/playing" || strings.HasPrefix(p, "/sessions/playing/") {
			return "/Sessions/Playing"
		}
	case "stremio":
		if strings.HasPrefix(p, "/sessions/lazy/") {
			return "/sessions/lazy/*"
		}
		if _, rest, ok := strings.Cut(strings.TrimPrefix(p, "/"), "/"); ok && strings.HasPrefix(rest, "stream/") {
			return "/*/stream/*"
		}
	}
	return ""
}
