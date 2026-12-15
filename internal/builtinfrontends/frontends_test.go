package builtinfrontends

import "testing"

func TestAdapterPrefix(t *testing.T) {
	for _, prefix := range []string{
		"/", "/library", "/:/resources", "/video", "/photo", "/hubs", "/identity",
		"/playQueues/history", "/jellyfin", "/EMBY/custom", "/vela", "/ether", "/silo",
		"/api", "/api/v2/status", "/web", "/xtream", "/timeshift", "/get.php", "/streaming", "/ſilo",
		"/stremio", "/webdav", "/dlna", "/m3u", "/.well-known", "/arr-download",
		"/opds/../library", "//opds",
	} {
		if err := ValidateAdapterPrefix(prefix); err == nil {
			t.Errorf("accepted %q", prefix)
		}
	}
	for _, prefix := range []string{"/opds/v2/", "/subsonic", "/api/reader", "/library-reader", "/.well-known/plugin", "/streaming/reader"} {
		if err := ValidateAdapterPrefix(prefix); err != nil {
			t.Errorf("rejected %q: %v", prefix, err)
		}
	}
}
