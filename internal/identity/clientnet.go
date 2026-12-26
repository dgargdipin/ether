package identity

import (
	"context"
	"net/http"
	"net/netip"

	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
)

// LAN reports whether an address belongs to a LAN, overlay, or host interface subnet.
func LAN(ip netip.Addr) bool { return clientnet.LAN(ip) }

// ClientNet applies the shared frontend peer/proxy trust grammar.
func ClientNet(r *http.Request, trusted ...netip.Prefix) (netip.Addr, bool) {
	return clientnet.ClientNet(r, trusted...)
}

// TrustedPeer reports whether r's connecting peer is loopback or a trusted proxy.
func TrustedPeer(r *http.Request, trusted ...netip.Prefix) bool {
	return clientnet.TrustedPeer(r, trusted...)
}

// ProxyPrefixes parses configured peer IPs and networks; invalid entries grant no trust.
func ProxyPrefixes(cidrs []string) []netip.Prefix { return clientnet.ProxyPrefixes(cidrs) }

// ValidateProxyEntry accepts an IP address, CIDR range or proxy host or container name.
func ValidateProxyEntry(raw string) error { return clientnet.ValidateProxyEntry(raw) }

// HasProxyHostNames reports whether a trusted-proxy list names a host, whose
// resolved addresses can change without a configuration change.
func HasProxyHostNames(entries []string) bool { return clientnet.HasProxyHostNames(entries) }

// UntrustedForwarderSighting is an untrusted home-network peer that forwards
// public client addresses, usually a reverse proxy that is not trusted yet.
type UntrustedForwarderSighting = clientnet.UntrustedForwarderSighting

// UntrustedForwarders lists recent untrusted forwarding peers not covered by trusted.
func UntrustedForwarders(trusted ...netip.Prefix) []UntrustedForwarderSighting {
	return clientnet.UntrustedForwarders(trusted...)
}

// LookupProxyHost resolves a proxy name, falling back to Docker's embedded DNS.
func LookupProxyHost(ctx context.Context, host string) ([]netip.Addr, error) {
	return clientnet.LookupProxyHost(ctx, host)
}

// LookupProxyAddr reverse-resolves a proxy address, falling back to Docker's embedded DNS.
func LookupProxyAddr(ctx context.Context, addr string) ([]string, error) {
	return clientnet.LookupProxyAddr(ctx, addr)
}
