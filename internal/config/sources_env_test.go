package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestEnvironmentProviderDeclarations(t *testing.T) {
	dir := t.TempDir()
	open := func() *Store {
		t.Helper()
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if err := open().Update(func(c *Config) error {
		c.Usenet.Providers = []UsenetProvider{{ID: "news", Host: "saved.example.com"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(dir, "sources.json")
	if err := os.WriteFile(file, []byte(`{"usenet":{"providers":[{"id":"news","host":"mounted.example.com"}]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(SourcesFileEnv, file)
	t.Setenv("ETHER_TEST_PROVIDER_SECRET", "test-provider-secret")
	t.Setenv(UsenetProvidersEnv, `[{"id":"news","host":"env.example.com","password":"${ETHER_TEST_PROVIDER_SECRET}"}]`)
	t.Setenv(DebridProvidersEnv, `[{"id":"declared-torbox-id","kind":"torbox","apiKey":"${ETHER_TEST_PROVIDER_SECRET}","enabled":false}]`)
	s := open()
	initial := s.Get()
	news := initial.Usenet.Providers
	accounts := initial.Debrid.Providers
	if len(news) != 1 || news[0].ID != "news" || news[0].Host != "env.example.com" || !news[0].Enabled ||
		news[0].Password != "test-provider-secret" || len(accounts) != 1 || accounts[0].ID != "declared-torbox-id" ||
		accounts[0].APIKey != "test-provider-secret" || accounts[0].Enabled {
		t.Fatal("environment rows did not override by ID or resolve their secrets")
	}
	for _, tc := range []struct {
		variable string
		edit     func(*Config)
	}{
		{UsenetProvidersEnv, func(c *Config) { c.Usenet.Providers[0].Host = "changed.example.com" }},
		{DebridProvidersEnv, func(c *Config) { c.Debrid.Providers = nil }},
	} {
		err := s.Update(func(c *Config) error { tc.edit(c); return nil })
		var locked *SourceFileLockError
		if !errors.As(err, &locked) || locked.Environment != tc.variable {
			t.Fatalf("expected row locked by %s, got %v", tc.variable, err)
		}
	}
	if err := s.Update(func(c *Config) error { c.Debrid.CachedOnly = true; return nil }); err != nil {
		t.Fatal(err)
	}
	next := open().Get()
	if !reflect.DeepEqual(next.Usenet.Providers, news) || !reflect.DeepEqual(next.Debrid.Providers, accounts) || !next.Debrid.CachedOnly {
		t.Fatal("restart changed declared rows or dropped an unrelated edit")
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"test-provider-secret", "env.example.com", "mounted.example.com", "declared-torbox-id"} {
		if strings.Contains(string(data), value) {
			t.Fatal("declaration was written into config.json")
		}
	}
	t.Setenv(UsenetProvidersEnv, "")
	t.Setenv(DebridProvidersEnv, "")
	if c := open().Get(); c.Usenet.Providers[0].Host != "mounted.example.com" || len(c.Debrid.Providers) != 0 {
		t.Fatal("removing environment declarations did not restore the mounted config")
	}
	t.Setenv(SourcesFileEnv, "")
	if c := open().Get(); c.Usenet.Providers[0].Host != "saved.example.com" {
		t.Fatal("removing mounted declarations did not restore the saved config")
	}
}

func TestEnvironmentProvidersRejectInvalidDeclarations(t *testing.T) {
	for _, tc := range []struct{ raw, problem string }{
		{`{"apiKey":"test-secret"}`, "expected a JSON array"},
		{`[{"id":"same","apiKey":"test-secret"},{"id":"same"}]`, "must be unique"},
		{`[{"apiKey":"test-secret"}]`, "must be nonempty"},
		{`[{"id":"declared-torbox-id","apiKey":"test-secret","apiKeyFile":"missing"}]`, "either the secret or its file"},
		{`[{"id":"declared-torbox-id","test-secret":true}]`, "expected a JSON array"},
	} {
		t.Setenv(DebridProvidersEnv, tc.raw)
		_, err := Open(t.TempDir())
		if err == nil || !strings.Contains(err.Error(), tc.problem) || strings.Contains(err.Error(), "test-secret") {
			t.Fatal("expected a validation error without input values")
		}
	}
}
