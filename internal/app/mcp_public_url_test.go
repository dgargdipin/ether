package app

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestMCPAllowedHostsIncludesConfiguredPublicHosts(t *testing.T) {
	cfg := config.Config{}
	cfg.Plex.CustomURLs = []string{"https://plex.example.com:8443", "http://192.168.1.5:32400"}
	cfg.Plex.PublicHost = "home.example.com:32400"
	cfg.Frontends = map[string]config.Frontend{
		"jellyfin": {PublishedAddresses: []string{"https://jellyfin.example.com"}},
	}

	t.Setenv(config.PublicURLEnv, "")
	hosts := mcpAllowedHosts(cfg)
	for _, want := range []string{"plex.example.com", "home.example.com", "jellyfin.example.com"} {
		if !slices.Contains(hosts, want) {
			t.Errorf("hosts %v missing %q", hosts, want)
		}
	}
	if slices.Contains(hosts, "192.168.1.5") {
		t.Errorf("IP literals need no allowlist entry: %v", hosts)
	}
	if slices.Contains(hosts, "alice.example.com") || slices.Contains(hosts, "evil.example.com") {
		t.Errorf("unconfigured host allowed: %v", hosts)
	}

	// ETHER_PUBLIC_URL replaces the saved Plex addresses, so only its
	// host (plus per-app published addresses) is accepted.
	t.Setenv(config.PublicURLEnv, "https://alice.example.com:443")
	hosts = mcpAllowedHosts(cfg)
	if !slices.Contains(hosts, "alice.example.com") {
		t.Errorf("hosts %v missing the public URL host", hosts)
	}
	if slices.Contains(hosts, "plex.example.com") || slices.Contains(hosts, "home.example.com") {
		t.Errorf("saved hosts should be replaced by the public URL: %v", hosts)
	}
	if !slices.Contains(hosts, "jellyfin.example.com") {
		t.Errorf("per-app published host dropped: %v", hosts)
	}
}

func TestMCPPublicOriginRequiresMatchingAuthorityAndTrustedHTTPS(t *testing.T) {
	t.Setenv(config.TrustedProxiesEnv, "172.20.0.5")
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg}

	const public = "https://ether.example.com"
	const trusted = "172.20.0.5:5000"
	for _, tc := range []struct {
		name, configured, request, peer, proto, want string
	}{
		{"default port omitted by proxy", public + ":443", "http://ether.example.com", trusted, "https", public},
		{"default port preserved by proxy", public, "http://ETHER.EXAMPLE.COM:443", trusted, "https", public},
		{"matching non-default port", public + ":8443", "http://ether.example.com:8443", trusted, "https", public + ":8443"},
		{"mismatched non-default port", public + ":8443", "http://ether.example.com:9443", trusted, "https", ""},
		{"missing non-default port", public + ":8443", "http://ether.example.com", trusted, "https", ""},
		{"unexpected non-default port", public, "http://ether.example.com:8443", trusted, "https", ""},
		{"untrusted peer", public, "http://ether.example.com", "172.20.0.6:5000", "https", ""},
		{"unconfigured loopback peer", public, "http://ether.example.com", "127.0.0.1:5000", "https", ""},
		{"loopback request", public, "http://localhost:32400", trusted, "https", ""},
		{"LAN request", public, "http://192.168.1.5:32400", trusted, "https", ""},
		{"direct TLS", public, public, trusted, "http", ""},
		{"no forwarded scheme", public, "http://ether.example.com", trusted, "", ""},
		{"forwarded HTTP", public, "http://ether.example.com", trusted, "http", ""},
		{"invalid forwarded scheme", public, "http://ether.example.com", trusted, "ftp", ""},
		{"no configured public address", "", "http://ether.example.com", trusted, "https", ""},
		{"configured HTTP address", "http://ether.example.com", "http://ether.example.com", trusted, "https", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.PublicURLEnv, tc.configured)
			req := httptest.NewRequest(http.MethodGet, tc.request+"/.well-known/oauth-authorization-server", nil)
			req.RemoteAddr = tc.peer
			req.Header.Set("X-Forwarded-Proto", tc.proto)
			req.Header.Set("X-Forwarded-Host", "ether.example.com")
			req.Header.Set("X-Forwarded-Port", "443")
			req.Header.Set("X-Forwarded-Prefix", "/ignored")
			req.Header.Set("X-Forwarded-For", "172.20.0.5")
			req.Header.Set("Forwarded", "host=ether.example.com;proto=https")
			if got := a.mcpPublicOrigin(req); got != tc.want {
				t.Errorf("public origin = %q, want %q", got, tc.want)
			}
		})
	}
}
