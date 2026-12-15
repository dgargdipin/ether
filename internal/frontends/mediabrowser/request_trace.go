package mediabrowser

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

var sessionTraceKey = []byte(rand.Text())

// This description can appear in Activity and in exported support data.
// Never put raw URLs, query values, credential names, or caller-supplied
// parameter names in it. Only known routes and fixed playback fields enter it.
func playbackRequestTrace(rt route.Route, r *http.Request) string {
	pattern := rt.Pattern
	switch pattern {
	case "/Videos/{id}/{name}", "/Audio/{id}/{name}":
		name := strings.ToLower(r.PathValue("name"))
		switch {
		case name == "stream", name == "universal", name == "master.m3u8", name == "main.m3u8":
		case strings.HasPrefix(name, "stream."):
			name = "stream.{container}"
		default:
			name = "{name}"
		}
		pattern = strings.Replace(pattern, "{name}", name, 1)
	case "/sessions/lazy/{path...}":
		pattern = "/sessions/lazy/{grant}/{media}"
	case "/sessions/media/{path...}":
		pattern = "/sessions/media/{session}/{grant}/{media}"
	case "/Items/{id}/PlaybackInfo", "/LiveStreams/Open", "/Items/{id}/Download", "/Items/{id}/File",
		"/Items/{id}/Intros", "/Users/{userId}/Items/{id}/Intros", "/Items/{id}", "/Users/{userId}/Items/{id}",
		"/Videos/{id}/index.bif", trickplaySheetRoute, "/Items/{id}/Images/Thumbnail", hlsRenditionAlias, videoHLSSegments, videoHLSLegacy, videoHLSJoined:
	default:
		return ""
	}
	parts := []string{rt.Method + " " + pattern}
	query := r.URL.Query()
	var keys []string
	for _, name := range []string{
		"AudioStreamIndex", "AutoOpenLiveStream", "Container", "DeviceId",
		"EnableDirectPlay", "EnableDirectStream", "EnableTranscoding", "IsPlayback",
		"Limit", "LiveStreamId", "MaxStreamingBitrate", "MediaSourceId",
		"PlaySessionId", "StartTimeTicks", "Static", "SubtitleStreamIndex",
	} {
		if len(route.Query(query, name)) > 0 {
			keys = append(keys, name)
		}
	}
	if len(keys) != 0 {
		parts[0] += "?" + strings.Join(keys, "&")
	}
	if r.Header.Get("Range") != "" {
		parts = append(parts, "Range")
	}
	for _, name := range []string{"IsPlayback", "Static", "AutoOpenLiveStream"} {
		if values := route.Query(query, name); len(values) == 1 {
			if flag, err := strconv.ParseBool(values[0]); err == nil {
				parts = append(parts, name+"="+strconv.FormatBool(flag))
			}
		}
	}
	if values := route.Query(query, "PlaySessionId"); len(values) == 1 {
		parts = append(parts, playbackSessionReference("PlaySessionId", values[0]))
	}
	if values := route.Query(query, "LiveStreamId"); len(values) == 1 {
		parts = append(parts, playbackSessionReference("LiveStreamId", values[0]))
	}
	return strings.Join(parts, " · ")
}

func playbackSessionReference(name, value string) string {
	if value == "" {
		return name + "=∅"
	}
	// Use a per-process key so an arbitrary client value, including a
	// credential pasted into the wrong field, never becomes a public hash.
	mac := hmac.New(sha256.New, sessionTraceKey)
	_, _ = mac.Write([]byte(value))
	return name + "=#" + hex.EncodeToString(mac.Sum(nil)[:8])
}

func tracePlaybackInfoBody(r *http.Request, body playbackRequest) *http.Request {
	ctx := r.Context()
	trace := frontend.PlaybackRequestTrace(ctx)
	if trace == "" {
		return r
	}
	if body.IsPlayback != nil {
		trace += " · body.IsPlayback=" + strconv.FormatBool(*body.IsPlayback)
	}
	if body.PlaySessionId != "" {
		trace += " · " + playbackSessionReference("body.PlaySessionId", body.PlaySessionId)
	}
	if body.LiveStreamId != "" {
		trace += " · " + playbackSessionReference("body.LiveStreamId", body.LiveStreamId)
	}
	return r.WithContext(frontend.WithPlaybackRequestTrace(ctx, trace))
}
