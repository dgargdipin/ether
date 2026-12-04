package config

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestIntegrationEnvironmentLocksKeepConsoleSettings(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(c *Config) error {
		c.Trakt.ClientSecret = "saved-secret"
		c.Prowlarr.URL = "https://saved.example.com"
		c.Server.Port = 32499
		c.Frontends = map[string]Frontend{"jellyfin": {Enabled: true, PublishedAddresses: []string{"https://saved-jf.example.com"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, variable := range integrationEnvironment {
		value := "override-value"
		if variable == "ETHER_PROWLARR_URL" {
			value = "https://prowlarr.example.com"
		}
		t.Setenv(variable, value)
	}
	t.Setenv(PublishedAddressesEnv, "jellyfin=https://JF.example.com/,vela=https://vela.example.com")
	t.Setenv("ETHER_PORT", "32566")
	t.Setenv("ETHER_SEEK_PREVIEWS", "off")
	store, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := store.Get()
	if got.Transcode.SeekPreviews || store.EnvironmentLock("transcode.seekPreviews") != "ETHER_SEEK_PREVIEWS" || got.Server.Port != 32566 || !got.Trakt.Enabled || !got.Simkl.Enabled ||
		got.Trakt.ClientSecret != "override-value" || got.Markers.SkipDBAPIKey != "override-value" ||
		got.Frontends["jellyfin"].EffectivePublishedAddresses()[0] != "https://jf.example.com" {
		t.Fatalf("missing effective environment values")
	}
	if got := len(store.EnvironmentLocks()); got != len(integrationEnvironment)+6 {
		t.Fatalf("reported %d environment locks", got)
	}
	err = store.Update(func(c *Config) error {
		c.Trakt.Enabled = false
		return nil
	})
	var lock *OperatorLockError
	if !errors.As(err, &lock) || lock.Path != "trakt.enabled" {
		t.Fatalf("changed a locked switch: %v", err)
	}
	if err := store.Update(func(c *Config) error {
		c.Server.FriendlyName = "Saved name"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"override-value", "https://jf.example.com", "https://vela.example.com", "https://prowlarr.example.com"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatal("an override was persisted")
		}
	}
	for _, variable := range store.EnvironmentLocks() {
		t.Setenv(variable, "")
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got = reopened.Get()
	if !got.Transcode.SeekPreviews || got.Server.Port != 32499 || got.Prowlarr.URL != "https://saved.example.com" || got.Trakt.Enabled ||
		got.Trakt.ClientSecret != "saved-secret" || got.Server.FriendlyName != "Saved name" ||
		got.Frontends["jellyfin"].EffectivePublishedAddresses()[0] != "https://saved-jf.example.com" {
		t.Fatalf("saved values did not return after removing overrides")
	}
	if _, ok := got.Frontends["vela"]; ok {
		t.Fatal("environment-only frontend entry was persisted")
	}
}
