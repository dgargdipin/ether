package app

import (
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
