package admin

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestValidateEnvironmentLocksPublicURL(t *testing.T) {
	h := &Handler{}

	prev := config.Config{}
	prev.Plex.CustomURLs = []string{"https://saved.example.com"}
	prev.Plex.PublicHost = "home.example.com"
	prev.Plex.PublicPort = 32400

	next := prev
	next.Plex.CustomURLs = []string{"http://192.168.7.129:3400/"}
	next.Plex.RemoteAccess = true
	next.Plex.UseUPnP = true
	next.Plex.PublicHost = "elsewhere.example.com"
	next.Plex.PublicPort = 443

	t.Setenv(config.PublicURLEnv, "")
	if errs := h.validateEnvironmentLocks(next, prev); len(errs) != 0 {
		t.Fatalf("unset: errs = %+v", errs)
	}

	t.Setenv(config.PublicURLEnv, "https://alice.example.com:443")
	errs := h.validateEnvironmentLocks(next, prev)
	want := map[string]bool{
		"plex.remoteAccess": false,
		"plex.useUpnp":      false,
		"plex.publicHost":   false,
		"plex.publicPort":   false,
	}
	for _, e := range errs {
		if _, ok := want[e.Field]; !ok {
			t.Errorf("unexpected lock error: %+v", e)
		}
		want[e.Field] = true
	}
	for field, seen := range want {
		if !seen {
			t.Errorf("missing lock error for %s: %+v", field, errs)
		}
	}
	// Unchanged values pass, so unrelated saves still work.
	if errs := h.validateEnvironmentLocks(prev, prev); len(errs) != 0 {
		t.Fatalf("unchanged: errs = %+v", errs)
	}
}

func TestPublishedMainOriginUsesEnvPublicURL(t *testing.T) {
	cfg := config.Config{}
	cfg.Plex.CustomURLs = []string{"https://saved.example.com:8443"}
	cfg.Plex.PublicHost = "home.example.com"

	t.Setenv(config.PublicURLEnv, "")
	if got, ok := publishedMainOrigin(cfg); !ok || got != "https://saved.example.com:8443" {
		t.Fatalf("unset: %q %v", got, ok)
	}

	t.Setenv(config.PublicURLEnv, "https://alice.example.com:443")
	if got, ok := publishedMainOrigin(cfg); !ok || got != "https://alice.example.com:443" {
		t.Fatalf("env: %q %v", got, ok)
	}
	if !publicRouteHost(cfg, "alice.example.com") {
		t.Fatal("env host should be a public route host")
	}
	if publicRouteHost(cfg, "saved.example.com") {
		t.Fatal("saved host should be replaced by the env host")
	}

	t.Setenv(config.PublicURLEnv, "garbage")
	if got, ok := publishedMainOrigin(cfg); ok || got != "" {
		t.Fatalf("invalid env should publish no origin: %q %v", got, ok)
	}
}
