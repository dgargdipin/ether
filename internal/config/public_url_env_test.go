package config

import (
	"slices"
	"testing"
)

func TestEnvPublicURLNormalization(t *testing.T) {
	tests := []struct{ raw, want string }{
		{"https://alice.example.com:443", "https://alice.example.com:443"},
		{"  https://Alice.Example.COM/  ", "https://alice.example.com"},
		{"http://ether.example.com:32400", "http://ether.example.com:32400"},
		{"https://[2001:db8::1]:8443", "https://[2001:db8::1]:8443"},
		{"", ""},
		{"alice.example.com", ""},
		{"ftp://alice.example.com", ""},
		{"https://alice.example.com/path", ""},
		{"https://user@alice.example.com", ""},
		{"https://alice.example.com?x=1", ""},
		{"https://alice.example.com:99999", ""},
		{"https://", ""},
	}
	for _, tc := range tests {
		t.Setenv(PublicURLEnv, tc.raw)
		if got := EnvPublicURL(); got != tc.want {
			t.Errorf("EnvPublicURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestEnvPublicURLEffectivePlex(t *testing.T) {
	saved := Plex{
		RemoteAccess: true,
		UseUPnP:      true,
		PublicPort:   32400,
		PublicHost:   "home.example.com",
		CustomURLs:   []string{"https://saved.example.com:8443"},
	}

	t.Setenv(PublicURLEnv, "")
	if got := saved.EffectiveCustomURLs(); !slices.Equal(got, saved.CustomURLs) {
		t.Fatalf("unset: EffectiveCustomURLs = %v", got)
	}
	if !saved.EffectiveRemoteAccess() || !saved.EffectiveUseUPnP() || saved.SkipPlexDirectCert() {
		t.Fatalf("unset: saved settings should apply")
	}
	if saved.EffectivePublicHost() != "home.example.com" || saved.EffectivePublicPort() != 32400 {
		t.Fatalf("unset: host/port = %q/%d", saved.EffectivePublicHost(), saved.EffectivePublicPort())
	}

	t.Setenv(PublicURLEnv, "https://alice.example.com:443")
	if got := saved.EffectiveCustomURLs(); !slices.Equal(got, []string{"https://alice.example.com:443"}) {
		t.Fatalf("https: EffectiveCustomURLs = %v", got)
	}
	if saved.EffectiveRemoteAccess() || saved.EffectiveUseUPnP() {
		t.Fatalf("https: remote access and UPnP must be off")
	}
	if !saved.SkipPlexDirectCert() {
		t.Fatalf("https: plex.direct certificate should be skipped")
	}
	if saved.EffectivePublicHost() != "alice.example.com" || saved.EffectivePublicPort() != 443 {
		t.Fatalf("https: host/port = %q/%d", saved.EffectivePublicHost(), saved.EffectivePublicPort())
	}
	if EnvPublicURLHost() != "alice.example.com" {
		t.Fatalf("EnvPublicURLHost = %q", EnvPublicURLHost())
	}

	t.Setenv(PublicURLEnv, "http://alice.example.com:8080")
	if saved.SkipPlexDirectCert() {
		t.Fatalf("http: only https skips the plex.direct certificate")
	}
	if saved.EffectivePublicPort() != 8080 {
		t.Fatalf("http: port = %d", saved.EffectivePublicPort())
	}

	t.Setenv(PublicURLEnv, "https://alice.example.com")
	if saved.EffectivePublicPort() != 443 {
		t.Fatalf("https default port = %d", saved.EffectivePublicPort())
	}

	// A set-but-invalid value fails closed: nothing is published instead
	// of falling back to the saved addresses.
	t.Setenv(PublicURLEnv, "not a url")
	if !EnvPublicURLSet() || EnvPublicURL() != "" {
		t.Fatalf("invalid: set=%v url=%q", EnvPublicURLSet(), EnvPublicURL())
	}
	if got := saved.EffectiveCustomURLs(); got != nil {
		t.Fatalf("invalid: EffectiveCustomURLs = %v, want nil", got)
	}
	if saved.EffectiveRemoteAccess() || saved.EffectiveUseUPnP() {
		t.Fatalf("invalid: remote access and UPnP must stay off")
	}
}
