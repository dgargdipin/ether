package clientnet

import (
	"net/http"
	"net/netip"
	"strings"
)

var clientAddressHeaders = [...]string{"X-Forwarded-For", "Forwarded", "X-Real-IP", "CF-Connecting-IP", "True-Client-IP"}

func hasForwardingAddresses(r *http.Request) bool {
	for _, name := range clientAddressHeaders {
		if len(r.Header.Values(name)) > 0 {
			return true
		}
	}
	return len(r.Header.Values("Via")) > 0
}

// forwardedClient evaluates each chain independently. Address headers must
// agree about the connecting client. Vendor headers can corroborate a chain
// but a generic trusted proxy may pass them through unmodified.
func forwardedClient(r *http.Request, trusted []netip.Prefix) (client netip.Addr, allLocal, valid bool) {
	allLocal = true
	for _, name := range clientAddressHeaders {
		values := r.Header.Values(name)
		if len(values) == 0 {
			continue
		}
		hops := forwardingHops(name, values)
		if len(hops) == 0 {
			return netip.Addr{}, false, false
		}
		for _, hop := range hops {
			allLocal = allLocal && LAN(hop)
		}
		candidate := nearestForwardedClient(hops, trusted)
		if client.IsValid() {
			if client != candidate {
				return netip.Addr{}, false, false
			}
		} else {
			if name == "CF-Connecting-IP" || name == "True-Client-IP" {
				return netip.Addr{}, false, false
			}
			client = candidate
		}
	}
	// Via identifies proxies, without identifying who connected to them.
	if !client.IsValid() && len(r.Header.Values("Via")) > 0 {
		return netip.Addr{}, false, false
	}
	return client, allLocal, true
}

func forwardingHops(name string, values []string) []netip.Addr {
	var raw []string
	switch name {
	case "X-Forwarded-For", "Forwarded":
		for _, value := range values {
			raw = append(raw, strings.Split(value, ",")...)
		}
	default:
		if len(values) != 1 {
			return nil
		}
		raw = values
	}
	hops := make([]netip.Addr, 0, len(raw))
	for _, text := range raw {
		if name == "Forwarded" {
			var node string
			for _, part := range strings.Split(text, ";") {
				key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
				if ok && strings.EqualFold(strings.TrimSpace(key), "for") {
					if node != "" {
						return nil
					}
					node = strings.TrimSpace(value)
					if node == "" {
						return nil
					}
				}
			}
			text = node
		}
		hop := parseForwardedAddr(text)
		if !hop.IsValid() || hop.IsUnspecified() || hop.IsMulticast() {
			return nil
		}
		hops = append(hops, hop)
	}
	return hops
}

func parseForwardedAddr(raw string) netip.Addr {
	text := strings.TrimSpace(raw)
	if len(text) >= 2 && text[0] == '"' && text[len(text)-1] == '"' {
		text = text[1 : len(text)-1]
	}
	if pair, err := netip.ParseAddrPort(text); err == nil {
		return pair.Addr().Unmap().WithZone("")
	}
	if len(text) >= 2 && text[0] == '[' && text[len(text)-1] == ']' {
		text = text[1 : len(text)-1]
	}
	addr, _ := netip.ParseAddr(text)
	return addr.Unmap().WithZone("")
}

func nearestForwardedClient(hops []netip.Addr, trusted []netip.Prefix) netip.Addr {
	var nearest netip.Addr
	for i := len(hops) - 1; i >= 0; i-- {
		hop := hops[i]
		if isTrustedAddr(hop, trusted) {
			continue
		}
		if !LAN(hop) {
			return hop
		}
		if !nearest.IsValid() {
			nearest = hop
		}
	}
	if nearest.IsValid() {
		return nearest
	}
	return hops[0]
}
