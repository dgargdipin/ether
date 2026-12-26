package safefetch

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/egress"
)

func TestConfiguredSourceProxyDNS(t *testing.T) {
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	previous := egress.Current()
	t.Cleanup(func() { egress.Set(previous) })
	egress.Set(egress.Policy{
		Enabled: true,
		Debrid:  true,
		Proxy:   &url.URL{Scheme: "socks5h", Host: "proxy.example:1080"},
	})

	dialStopped := errors.New("stop before any network access")
	var lookups, dials atomic.Int32
	tr := egress.Transport(egress.CapDebrid)
	tr.DialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
		dials.Add(1)
		if addr != "proxy.example:1080" {
			t.Errorf("dialed %q, want proxy endpoint", addr)
		}
		return nil, dialStopped
	}
	guard := &Guard{
		RequireProxyDNSOrigin: true,
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			lookups.Add(1)
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		},
	}
	rt := guard.Transport(tr)
	t.Cleanup(rt.(interface{ CloseIdleConnections() }).CloseIdleConnections)

	const target = "https://cdn.example/video"
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = rt.RoundTrip(req.WithContext(WithProxyDNSOrigin(req.Context(), target))); !errors.Is(err, dialStopped) {
		t.Fatalf("approved media request = %v", err)
	}
	if lookups.Load() != 0 || dials.Load() != 1 {
		t.Fatalf("approved request: got %d lookups and %d dials, want 0 and 1", lookups.Load(), dials.Load())
	}
	if _, err = rt.RoundTrip(req); !errors.Is(err, dialStopped) {
		t.Fatalf("unattested media request = %v", err)
	}
	if lookups.Load() != 1 || dials.Load() != 2 {
		t.Fatalf("unattested request: got %d lookups and %d dials, want 1 and 2", lookups.Load(), dials.Load())
	}

	public := (&Guard{LookupIP: guard.LookupIP}).Transport(tr)
	t.Cleanup(public.(interface{ CloseIdleConnections() }).CloseIdleConnections)
	for _, raw := range []string{"https://printer.local/", "https://router.lan/", "https://127.1/"} {
		local, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = public.RoundTrip(local); !errors.Is(err, ErrBlocked) {
			t.Errorf("%s: got %v, want a blocked destination", raw, err)
		}
	}
	if lookups.Load() != 1 || dials.Load() != 2 {
		t.Fatalf("blocked requests: got %d total lookups and %d dials, want 1 and 2", lookups.Load(), dials.Load())
	}
}

func TestProxyAndRedirectPolicyRecognizeLocalNames(t *testing.T) {
	for _, name := range []string{"printer.local", "router.lan", "host.home.arpa", "host.internal"} {
		u := &url.URL{Scheme: "https", Host: name}
		if err := validateProxyDestination(u); !errors.Is(err, ErrBlocked) {
			t.Errorf("proxy policy for %s = %v, want blocked", name, err)
		}
		if isPublicRegistrableHost(name) {
			t.Errorf("redirect policy classified %s as public", name)
		}
	}
	const name = "cdn.example.org"
	if err := validateProxyDestination(&url.URL{Scheme: "https", Host: name}); err != nil || !isPublicRegistrableHost(name) {
		t.Errorf("public policy for %s: %v", name, err)
	}
}
