package app

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/identity"
)

func TestWarnInvalidEnvTrustedProxies(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	t.Setenv(config.TrustedProxiesEnv, "10.42.0.0/16,traefik,10.0.0.0/99")
	warnInvalidEnvTrustedProxies(log)
	out := buf.String()
	if !strings.Contains(out, "position=3") || strings.Count(out, "level=WARN") != 1 || strings.Contains(out, "10.0.0.0/99") {
		t.Fatalf("unexpected warnings: %s", out)
	}
}

func TestEnvTrustedProxiesResolveForwardedClient(t *testing.T) {
	store, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	client := func() netip.Addr {
		r := httptest.NewRequest("GET", "/ether/", nil)
		r.RemoteAddr = "10.42.1.1:41000"
		r.Header.Set("X-Forwarded-For", "192.168.0.20")
		ip, _ := identity.ClientNet(r, identity.ProxyPrefixes(store.TrustedProxyCIDRs())...)
		return ip
	}
	t.Setenv(config.TrustedProxiesEnv, "")
	if got := client(); got == netip.MustParseAddr("192.168.0.20") {
		t.Fatal("an untrusted proxy's forwarded address was used")
	}
	t.Setenv(config.TrustedProxiesEnv, "10.42.0.0/16")
	if got := client(); got != netip.MustParseAddr("192.168.0.20") {
		t.Fatalf("ETHER_TRUSTED_PROXIES was not applied: client %v", got)
	}
	f := nodeFacts{Server: config.Server{TrustedProxyCIDRs: []string{"192.168.1.5"}}}
	if got := f.Server.EffectiveTrustedProxyCIDRs(); len(got) != 1 || got[0] != "10.42.0.0/16" {
		t.Fatalf("recovery mode would trust %q", got)
	}
}
