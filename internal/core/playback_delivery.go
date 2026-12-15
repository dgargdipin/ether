package core

import "net/http"

// PlaybackMediaDelivered reports whether a response has written playback
// media bytes. Callers that need a complete response check that separately.
func PlaybackMediaDelivered(method string, media bool, status int, written int64) bool {
	return method == http.MethodGet && media && written > 0 &&
		(status == http.StatusOK || status == http.StatusPartialContent)
}
