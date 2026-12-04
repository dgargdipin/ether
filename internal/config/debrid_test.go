package config

import (
	"os"
	"strings"
	"testing"
)

func TestDebridDefaultsAndSealedKeys(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c := s.Get().Debrid; !c.CachedOnly || !c.RemoveUncached || c.EnabledProviders() {
		t.Fatalf("defaults %+v", c)
	}
	if err := s.Update(func(c *Config) error {
		c.Debrid.Providers = []DebridProvider{{ID: "rd", Kind: DebridRealDebrid, APIKey: "debrid-secret-key", Enabled: true, ThroughputMbps: 100}}
		c.Indexers = []Indexer{{ID: "tz", URL: "https://tz", Protocol: "torrent"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "debrid-secret-key") {
		t.Fatal("debrid API key stored in clear text")
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := s2.Get()
	if c.Debrid.Providers[0].APIKey != "debrid-secret-key" || c.Debrid.Providers[0].ThroughputMbps != 100 ||
		!c.Debrid.EnabledProviders() || !c.Indexers[0].IsTorrent() {
		t.Fatalf("reload %+v", c.Debrid)
	}
	// An existing config without a debrid section keeps the defaults.
	if err := os.WriteFile(s.Path(), []byte(`{"server":{"port":32400}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s3, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c := s3.Get().Debrid; !c.CachedOnly || !c.RemoveUncached {
		t.Fatalf("legacy config defaults %+v", c)
	}
}

func TestDebridProblemsUseEffectiveManagedAddress(t *testing.T) {
	t.Setenv(DebridDefaultURLsEnv, "debridge=https://operator.example")
	t.Setenv(DebridDefaultURLsLockedEnv, "true")
	d := Debrid{Providers: []DebridProvider{
		{Kind: DebridDebridge, APIKey: "token", Enabled: true},
		{Kind: DebridDebridge, APIKey: "token", BaseURL: "stale address", Enabled: true},
		{Kind: DebridDebridge, Enabled: true},
	}}
	problems := d.ProviderProblems()
	if len(problems) != 1 || problems[0].Field != "debrid.providers[2].apiKey" {
		t.Fatalf("provider problems = %+v, want only the missing owner token", problems)
	}
}

func TestLockedDebridDefaultProtectsStoredAddress(t *testing.T) {
	const saved = "https://original.example"
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	err = store.Update(func(c *Config) error {
		c.Debrid.Providers = []DebridProvider{{ID: "debrid", Kind: DebridDebridge, BaseURL: saved}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(DebridDefaultURLsEnv, "debridge=https://operator.example")
	t.Setenv(DebridDefaultURLsLockedEnv, "true")
	store, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	setAddress := func(address string) error {
		return store.Update(func(c *Config) error {
			c.Debrid.Providers[0].BaseURL = address
			c.Debrid.Providers[0].APIKey = "owner-token"
			return nil
		})
	}
	if err := setAddress("https://forged.example"); err == nil {
		t.Fatal("forged locked address accepted")
	}
	if err := setAddress("https://operator.example"); err != nil {
		t.Fatal(err)
	}
	got := store.Get().Debrid.Providers[0]
	if got.BaseURL != saved || got.APIKey != "owner-token" || got.WithEffectiveBaseURL().BaseURL != "https://operator.example" {
		t.Fatalf("saved address %q, effective address %q, token saved: %v", got.BaseURL, got.WithEffectiveBaseURL().BaseURL, got.APIKey != "")
	}
}
