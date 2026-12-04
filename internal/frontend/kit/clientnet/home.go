package clientnet

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// ValidateHomeEntry accepts an IP, a non-wildcard CIDR or a dotted DNS name.
func ValidateHomeEntry(raw string) error {
	if _, err := ParseProxyEntry(raw); err == nil {
		return nil
	}
	if _, ok := homeHostName(raw); ok {
		return nil
	}
	return errors.New("enter a specific IP address, subnet, or fully qualified host name")
}

func homeHostName(raw string) (string, bool) {
	name, ok := proxyHostName(raw)
	labels := strings.Split(strings.TrimSuffix(name, "."), ".")
	if !ok || len(labels) < 2 {
		return "", false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' || strings.Contains(label, "_") {
			return "", false
		}
	}
	// Anchor the name so resolver search domains cannot change its meaning.
	return strings.TrimSuffix(name, ".") + ".", true
}

// HomePrefixes resolves owner-configured playback networks. DNS can contribute
// public answers, and uses a cache independent of reverse-proxy trust.
func HomePrefixes(entries []string) []netip.Prefix {
	return homeHosts.prefixes(entries, true)
}

// ClassifyHome adds configured networks to the playback locality decision.
func ClassifyHome(ip netip.Addr, entries []string) Locality {
	result := Classify(ip)
	if result.Local || !result.IP.IsValid() || result.IP.IsUnspecified() || result.IP.IsMulticast() {
		return result
	}
	for _, prefix := range HomePrefixes(entries) {
		if prefix.Contains(result.IP) {
			result.Local = true
			result.Reason = fmt.Sprintf("Home network (source %s, listed in Home networks)", result.IP)
			return result
		}
	}
	return result
}

// PlaybackLAN classifies a verified source for playback quality and policy.
func PlaybackLAN(ip netip.Addr, entries []string) bool {
	return ClassifyHome(ip, entries).Local
}
