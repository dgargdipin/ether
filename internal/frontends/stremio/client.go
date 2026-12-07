package stremio

import (
	"net/http"
	"strings"
)

// Stremio add-on requests carry no device profile. Map the requesting
// User-Agent to the product and platform used by the capability registry.
//
// Signals, checked in order:
//   - "nuvio" anywhere: Nuvio. Platform Android when the agent names Android
//     or okhttp, iOS when it names CFNetwork, Darwin, iPhone or iPad.
//     Nuvio TV's add-on HTTP client sends just Nuvio/<version>, without
//     a device or codec declaration.
//   - "okhttp/": a native Android app's HTTP stack (Stremio for Android and
//     Android TV, Nuvio's React Native fetch). These play through ExoPlayer,
//     libVLC or libmpv.
//   - "; wv)" with "Android": an Android WebView shell (the Stremio Android TV
//     app's UI) whose playback is a native player.
//   - "QtWebEngine" or the token "Stremio": Stremio's desktop shell, which
//     plays through mpv. "Android" in the same agent means the Android app.
//   - "libmpv", "mpv/", "VLC/", "LibVLC", "ExoPlayer": a native player that
//     fetched the list itself.
//
// An unrecognized agent leaves the platform unknown. Desktop shells can
// send ordinary browser agents, so those alone do not identify Web.
func stremioClient(userAgent string) (product, platform string) {
	ua := strings.ToLower(userAgent)
	android := strings.Contains(ua, "android")
	switch {
	case strings.Contains(ua, "nuvio"):
		switch {
		case android || strings.Contains(ua, "okhttp"):
			return "Nuvio", "Android"
		case strings.Contains(ua, "cfnetwork") || strings.Contains(ua, "darwin") || strings.Contains(ua, "iphone") || strings.Contains(ua, "ipad"):
			return "Nuvio", "iOS"
		case strings.HasPrefix(strings.TrimSpace(ua), "nuvio/"):
			return "Nuvio", "Android"
		}
		return "Nuvio", ""
	case strings.Contains(ua, "stremio web"):
		return "Stremio", "Web"
	case strings.HasPrefix(ua, "okhttp/"):
		return "Stremio", "Android"
	case android && strings.Contains(ua, "; wv)"):
		return "Stremio", "Android"
	case strings.Contains(ua, "qtwebengine") || strings.Contains(ua, "stremio"):
		if android {
			return "Stremio", "Android"
		}
		return "Stremio", "Desktop"
	case strings.Contains(ua, "libmpv") || strings.Contains(ua, "mpv/") || strings.Contains(ua, "vlc/") || strings.Contains(ua, "libvlc") || strings.Contains(ua, "exoplayer"):
		if android {
			return "Stremio", "Android"
		}
		return "Stremio", "Desktop"
	}
	return "Stremio", ""
}

func streamClient(r *http.Request) (product, platform string) {
	product, platform = stremioClient(r.UserAgent())
	if product == "Stremio" && platform == "" && r.Header.Get("Origin") == "https://web.stremio.com" {
		platform = "Web"
	}
	return product, platform
}
