package livetv

import (
	"net/http"
	"slices"
	"strings"
)

var playlistHeaderNames = [...]string{"User-Agent", "Referer"}

// Only explicit playback identity and referrer directives follow media to a
// provider-selected edge. Authentication, cookies and synthesized referring
// URLs remain confined to the source origin.
func redirectMediaHeaders(in map[string]string) http.Header {
	var h http.Header
	for k, v := range in {
		name := http.CanonicalHeaderKey(k)
		if (name == "User-Agent" || name == "Referer") && validInputHeader(name, v) {
			if h == nil {
				h = make(http.Header)
			}
			h.Set(name, v)
		}
	}
	return h
}
func applyMediaHeaders(req *http.Request, h http.Header) {
	if len(h) == 0 {
		return
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	for k, v := range h {
		req.Header[k] = append([]string(nil), v...)
	}
}
func playlistMediaHeader(h *map[string]string, key, value string) {
	name := ""
	switch strings.ToLower(strings.ReplaceAll(strings.TrimSpace(key), "_", "-")) {
	case "user-agent", "http-user-agent":
		name = "User-Agent"
	case "referer", "referrer", "http-referer", "http-referrer":
		name = "Referer"
	}
	value = strings.TrimSpace(value)
	if name == "" || !validInputHeader(name, value) {
		return
	}
	if *h == nil {
		*h = map[string]string{}
	}
	(*h)[name] = value
}

// Remember edits to the imported input, including an owner removing a header.
// Compare against the stored input so reordering it or editing a backup does
// not turn the provider's headers into overrides.
func rememberPlaylistHeaderEdits(inputs, previous []StreamSource, playlistID string) {
	prior := slices.IndexFunc(previous, func(src StreamSource) bool { return src.ID == playlistID })
	current := slices.IndexFunc(inputs, func(src StreamSource) bool { return src.ID == playlistID })
	if prior < 0 || current < 0 {
		return
	}
	old, next := previous[prior], &inputs[current]
	before, after := CleanInputHeaders(old.Headers), CleanInputHeaders(next.Headers)
	next.PlaylistHeaderOverrides = nil
	for _, name := range playlistHeaderNames {
		oldValue, hadHeader := before[name]
		newValue, hasHeader := after[name]
		if slices.Contains(old.PlaylistHeaderOverrides, name) || hadHeader != hasHeader || oldValue != newValue {
			next.PlaylistHeaderOverrides = append(next.PlaylistHeaderOverrides, name)
		}
	}
}

func refreshPlaylistHeaders(previous StreamSource, fresh map[string]string) map[string]string {
	headers := CleanInputHeaders(previous.Headers)
	for _, name := range playlistHeaderNames {
		if !slices.Contains(previous.PlaylistHeaderOverrides, name) {
			delete(headers, name)
		}
	}
	for _, name := range playlistHeaderNames {
		value, ok := fresh[name]
		if !ok || !validInputHeader(name, value) || slices.Contains(previous.PlaylistHeaderOverrides, name) || len(headers) == maxInputHeaders {
			continue
		}
		if headers == nil {
			headers = make(map[string]string)
		}
		headers[name] = value
	}
	if len(headers) == 0 {
		return nil
	}
	return headers
}
