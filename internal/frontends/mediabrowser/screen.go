package mediabrowser

import (
	"cmp"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

func playbackScreen(r *http.Request, product, platform, resolution, ratio string) caps.ScreenSize {
	// An embedded browser still identifies itself as a TV or console in
	// its runtime facts. Inspect the current request even for saved devices.
	identity := strings.ToLower(product + " " + platform + " " + r.UserAgent())
	for _, tv := range [...]string{"android", "apple tv", "appletv", "tvos", "fire tv", " aft", "roku", "tizen", "webos", "smart-tv", "smarttv", "hbbtv", "google tv", "chromecast", "xbox", "playstation", "nintendo"} {
		if strings.Contains(identity, tv) {
			return caps.ScreenSize{}
		}
	}
	client := strings.ToLower(strings.TrimSpace(product))
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "web":
		if client != "jellyfin web" && client != "emby web" && !isDesktopMediaBrowserClient(client) {
			return caps.ScreenSize{}
		}
	case "desktop", "windows", "macos", "linux", "":
		if !isDesktopMediaBrowserClient(client) {
			return caps.ScreenSize{}
		}
	default:
		return caps.ScreenSize{}
	}

	query := func(name string) string {
		if values := route.Query(r.URL.Query(), name); len(values) == 1 {
			return values[0]
		}
		return ""
	}
	resolution = cmp.Or(r.Header.Get("X-Emby-Device-Screen-Resolution"), r.Header.Get("X-MediaBrowser-Device-Screen-Resolution"), query("ScreenResolution"), resolution)
	if width, height := query("ScreenWidth"), query("ScreenHeight"); resolution == "" && width != "" && height != "" {
		resolution = width + "x" + height
	}
	ratio = cmp.Or(r.Header.Get("X-Emby-Device-Pixel-Ratio"), r.Header.Get("X-MediaBrowser-Device-Pixel-Ratio"), query("DevicePixelRatio"), ratio)
	return caps.ParseScreenResolution(resolution, ratio)
}
