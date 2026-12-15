package caps

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestNeedsSameOriginMedia(t *testing.T) {
	sameOrigin := []struct {
		name      string
		client    core.ClientCaps
		fetchMode string
	}{
		{"cors fetch mode", core.ClientCaps{}, "cors"},
		{"uppercase cors fetch mode", core.ClientCaps{}, " CORS "},
		{"jellyfin web", core.ClientCaps{Product: "Jellyfin Web"}, ""},
		{"jellyfin-web slug", core.ClientCaps{Product: "jellyfin-web"}, ""},
		{"emby web", core.ClientCaps{Product: "Emby Web"}, ""},
		{"emby web versioned", core.ClientCaps{Product: "Emby Web 4.8.10.0"}, ""},
		{"plex web", core.ClientCaps{Product: "Plex Web", Platform: "Chrome"}, ""},
		{"browser platform", core.ClientCaps{Product: "Custom Browser", Platform: "Web"}, ""},
	}
	for _, tc := range sameOrigin {
		if !NeedsSameOriginMedia(tc.client, tc.fetchMode) {
			t.Errorf("%s: NeedsSameOriginMedia(%+v, %q) = false, want true", tc.name, tc.client, tc.fetchMode)
		}
	}

	native := []struct {
		name      string
		client    core.ClientCaps
		fetchMode string
	}{
		{"infuse", core.ClientCaps{Product: "Infuse", Platform: "tvOS"}, ""},
		{"senplayer", core.ClientCaps{Product: "SenPlayer", Platform: "iOS"}, ""},
		{"vidhub", core.ClientCaps{Product: "VidHub", Platform: "iOS"}, ""},
		{"findroid", core.ClientCaps{Product: "Findroid", Platform: "Android"}, ""},
		{"swiftfin", core.ClientCaps{Product: "Swiftfin", Platform: "tvOS"}, ""},
		{"jellyfin android tv", core.ClientCaps{Product: "AndroidTV", Platform: "Android TV"}, ""},
		{"jellyfin android exoplayer", core.ClientCaps{Product: "Jellyfin Android", Platform: "Android"}, ""},
		{"jellyfin media player desktop", core.ClientCaps{Product: "Jellyfin Media Player", Platform: "Desktop"}, ""},
		{"emby theater desktop", core.ClientCaps{Product: "Emby Theater", Platform: "Desktop"}, ""},
		{"emby for ios", core.ClientCaps{Product: "Emby for iOS", Platform: "iOS"}, ""},
		{"plex for apple tv", core.ClientCaps{Product: "Plex for Apple TV", Platform: "tvOS"}, ""},
		{"no-cors fetch mode", core.ClientCaps{Product: "Player", Platform: "iOS"}, "no-cors"},
	}
	for _, tc := range native {
		if NeedsSameOriginMedia(tc.client, tc.fetchMode) {
			t.Errorf("%s: NeedsSameOriginMedia(%+v, %q) = true, want false", tc.name, tc.client, tc.fetchMode)
		}
	}
}

func TestDirectRequestRelayReason(t *testing.T) {
	t.Run("header credential relays with reason", func(t *testing.T) {
		for _, h := range []string{"Authorization", "Cookie", "X-Emby-Authorization", "X-Emby-Token", "X-MediaBrowser-Token", "X-Plex-Token"} {
			r := httptest.NewRequest(http.MethodGet, "/file", nil)
			r.Header.Set(h, "secret")
			ok, reason := DirectRequestRelayReason(r, "", core.ClientCaps{}, true)
			if ok || reason != "this request uses account headers" {
				t.Fatalf("%s: got (%v, %q)", h, ok, reason)
			}
		}
	})

	t.Run("conditional and nonstandard ranges relay quietly", func(t *testing.T) {
		for _, tc := range []struct {
			header, value string
		}{
			{"If-Range", `"etag"`},
			{"If-Match", `"etag"`},
			{"If-None-Match", `"etag"`},
			{"If-Modified-Since", "Mon, 02 Jan 2006 15:04:05 GMT"},
			{"If-Unmodified-Since", "Mon, 02 Jan 2006 15:04:05 GMT"},
			{"Range", "bytes=0-10,20-30"},
			{"Range", "items=0-10"},
			{"Range", "bytes=-0"},
		} {
			r := httptest.NewRequest(http.MethodGet, "/file", nil)
			r.Header.Set(tc.header, tc.value)
			ok, reason := DirectRequestRelayReason(r, "", core.ClientCaps{}, true)
			if ok || reason != "" {
				t.Fatalf("%s=%s: got (%v, %q), want (false, empty)", tc.header, tc.value, ok, reason)
			}
		}
	})

	t.Run("same-origin client relays when enabled", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "/file", nil)
		r.Header.Set("Range", "bytes=0-1023")
		r.Header.Set("Sec-Fetch-Mode", "cors")
		ok, reason := DirectRequestRelayReason(r, "", core.ClientCaps{}, true)
		if ok || reason != "this app requires media from Ether" {
			t.Fatalf("checkSameOrigin=true: got (%v, %q)", ok, reason)
		}
		ok, reason = DirectRequestRelayReason(r, "", core.ClientCaps{}, false)
		if !ok || reason != "" {
			t.Fatalf("checkSameOrigin=false: got (%v, %q), want (true, empty)", ok, reason)
		}
	})

	t.Run("valid single byte range is allowed", func(t *testing.T) {
		for _, rng := range []string{"", "bytes=0-", "bytes=0-1023", "bytes=-512"} {
			r := httptest.NewRequest(http.MethodGet, "/file", nil)
			if rng != "" {
				r.Header.Set("Range", rng)
			}
			ok, reason := DirectRequestRelayReason(r, "", core.ClientCaps{Product: "Infuse", Platform: "tvOS"}, true)
			if !ok || reason != "" {
				t.Fatalf("Range=%q: got (%v, %q), want (true, empty)", rng, ok, reason)
			}
		}
	})
}

func TestRequestQueryCredential(t *testing.T) {
	refused := []string{
		"https://ether.example/Videos/1/stream?Static=true&api_key=standing-secret",
		"https://ether.example/Videos/1/stream?ApiKey=standing-secret",
		"https://ether.example/Videos/1/stream?X-Emby-Token=standing-secret",
		"https://ether.example/Videos/1/stream?X-MediaBrowser-Token=standing-secret",
		"https://ether.example/Videos/1/stream?X-Emby-Authorization=MediaBrowser%20Token%3Dsecret",
		"https://ether.example/Videos/1/stream?X-Plex-Token=standing-secret",
		"https://ether.example/Videos/1/stream?Authorization=Bearer+secret",
		"https://ether.example/Videos/1/stream?token=standing-secret",
		"https://ether.example/Videos/1/stream?access_token=standing-secret",
		"https://ether.example/Videos/1/stream?X-Ether-Delivery-Token=grant",
		"https://ether.example/Videos/1/stream?bad=%ZZ",
	}
	for _, raw := range refused {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if !RequestQueryCredential(u) {
			t.Errorf("RequestQueryCredential(%q) = false, want true", raw)
		}
	}

	allowed := []string{
		"https://ether.example/sessions/media/id/grant/file",
		"https://ether.example/Videos/1/stream?Static=true&MediaSourceId=ms1",
	}
	for _, raw := range allowed {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if RequestQueryCredential(u) {
			t.Errorf("RequestQueryCredential(%q) = true, want false", raw)
		}
	}
}

func TestMeasuredDeliveryClientsMatchWireIdentityAndCredentials(t *testing.T) {
	previous := measuredDeliveryClients
	measuredDeliveryClients = []measuredDeliveryClient{
		{protocol: "plex", userAgentProduct: "TestPlex/1.2.3", credentialHeaders: []string{"X-Plex-Token"}, plexProduct: "Test Plex", plexPlatform: "Test OS"},
		{protocol: "jellyfin", userAgentProduct: "TestPlayer/1.2.3", credentialHeaders: []string{"Authorization"}, mediaBrowserClient: "Test Player", mediaBrowserVersion: "1.2.3"},
	}
	t.Cleanup(func() { measuredDeliveryClients = previous })

	plex := httptest.NewRequest(http.MethodGet, "/file", nil)
	plex.Header.Set("User-Agent", "Mozilla/5.0 (Test OS)TestPlex/1.2.3")
	plex.Header.Set("X-Plex-Token", "secret")
	plex.Header.Set("X-Plex-Product", "Test Plex")
	plex.Header.Set("X-Plex-Platform", "Test OS")
	if !DirectRequestHeadersSafe(plex, "plex") || DirectRequestHeadersSafe(plex, "jellyfin") {
		t.Fatal("Plex row must apply only on the Plex frontend")
	}
	for header, value := range map[string]string{"User-Agent": "TestPlex/1.2.30", "X-Plex-Platform": "Other OS", "Cookie": "session=another-secret"} {
		r := plex.Clone(plex.Context())
		r.Header.Set(header, value)
		if DirectRequestHeadersSafe(r, "plex") {
			t.Errorf("unmeasured %s matched Plex row", header)
		}
	}

	jellyfin := httptest.NewRequest(http.MethodGet, "/file", nil)
	jellyfin.Header.Set("User-Agent", "TestPlayer/1.2.3")
	jellyfin.Header.Set("Authorization", `MediaBrowser Client="Test Player", Version="1.2.3", Token="secret"`)
	if !DirectRequestHeadersSafe(jellyfin, "jellyfin") || DirectRequestHeadersSafe(jellyfin, "emby") {
		t.Fatal("Jellyfin measurement must not carry over to Emby")
	}
	jellyfin.Header.Set("If-Range", `"validator"`)
	if allowed, _ := DirectRequestRelayReason(jellyfin, "jellyfin", core.ClientCaps{}, true); allowed {
		t.Fatal("matching a measurement must preserve Range checks")
	}
}
