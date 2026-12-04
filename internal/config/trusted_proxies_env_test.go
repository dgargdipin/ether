package config

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestTrustedProxiesEnvPrecedence(t *testing.T) {
	saved := Server{TrustedProxyCIDRs: []string{"192.168.1.5"}}

	t.Setenv(TrustedProxiesEnv, "")
	if got := saved.EffectiveTrustedProxyCIDRs(); !slices.Equal(got, []string{"192.168.1.5"}) {
		t.Fatalf("without the env var: %q", got)
	}
	t.Setenv(TrustedProxiesEnv, "   ")
	if env, _ := EnvTrustedProxies(); env != nil || len(saved.EffectiveTrustedProxyCIDRs()) != 1 {
		t.Fatal("a blank env var replaced the saved list")
	}
	t.Setenv(TrustedProxiesEnv, " , , ")
	if env, _ := EnvTrustedProxies(); env == nil || len(saved.EffectiveTrustedProxyCIDRs()) != 0 {
		t.Fatal("a nonblank override fell back to saved proxy trust")
	}

	t.Setenv(TrustedProxiesEnv, " 10.42.0.0/16, traefik ,\n fd00::/8 ")
	want := []string{"10.42.0.0/16", "traefik", "fd00::/8"}
	if got := saved.EffectiveTrustedProxyCIDRs(); !slices.Equal(got, want) {
		t.Fatalf("env list did not replace the saved list: %q", got)
	}
	got := saved.EffectiveTrustedProxyCIDRs()
	got[0] = "changed"
	if env, _ := EnvTrustedProxies(); env[0] != "10.42.0.0/16" || saved.TrustedProxyCIDRs[0] != "192.168.1.5" {
		t.Fatal("the effective list is not a copy")
	}
}

func TestTrustedProxiesEnvNotSaved(t *testing.T) {
	t.Setenv(TrustedProxiesEnv, "10.42.0.0/16")
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.TrustedProxyCIDRs(); !slices.Equal(got, []string{"10.42.0.0/16"}) {
		t.Fatalf("store did not apply the env list: %q", got)
	}
	if err := s.Update(func(c *Config) error { c.Server.FriendlyName = "Ether test"; return nil }); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(s.Get().Server)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "10.42.0.0/16") {
		t.Fatal("ETHER_TRUSTED_PROXIES leaked into the saved settings")
	}
}
