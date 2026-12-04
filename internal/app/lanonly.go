package app

import (
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/braedonsaunders/ether/internal/identity"
)

// lanOnly keeps the owner UI off the internet: with remote access on, the
// Plex API is reachable through the port forward, but /ether/ answers only
// loopback, private (RFC 1918/4193), link-local and CGNAT (Tailscale)
// clients. Ether binds one port, so this has to be enforced per request.
//
// A client a proxy forwarded from outside is refused whichever machine the
// proxy runs on: forwarding headers naming a public hop deny even from an
// untrusted private peer (they can only lock their sender out, never let
// anyone in). allowRemote is the owner's opt-in ("Open this console from
// outside your network"); the console's own sign-in still admits only the
// owner's Plex account.
func lanOnly(next http.Handler, proxyCIDRs func() []string, allowRemote func() bool, exceptions ...func(*http.Request) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if allowRemote != nil && allowRemote() {
			next.ServeHTTP(w, r)
			return
		}
		var cidrs []string
		if proxyCIDRs != nil {
			cidrs = proxyCIDRs()
		}
		trusted := identity.ProxyPrefixes(cidrs)
		_, local := identity.ClientNet(r, trusted...)
		if !local && !identity.TrustedPeer(r, trusted...) {
			// ClientNet resolves no client behind an untrusted private
			// forwarder. That peer could reach the console directly, so
			// it is admitted unless its chain names a public hop.
			if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
				if peer, err := netip.ParseAddr(host); err == nil && identity.LAN(peer.Unmap()) {
					local = true
				}
			}
		}
		if !local || forwardedFromOutside(r) {
			for _, allows := range exceptions {
				if allows(r) {
					next.ServeHTTP(w, r)
					return
				}
			}
			http.Error(w, "The Ether console is only available on your home network. To open it from outside, turn on \"Open this console from outside your network\" under General › Server address.", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// forwardedFromOutside reports a forwarding header that names a public
// address anywhere in its chain.
func forwardedFromOutside(r *http.Request) bool {
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(v, ",")...)
	}
	for _, v := range r.Header.Values("Forwarded") {
		for _, element := range strings.Split(v, ",") {
			for _, param := range strings.Split(element, ";") {
				if k, val, ok := strings.Cut(strings.TrimSpace(param), "="); ok && strings.EqualFold(k, "for") {
					val = strings.Trim(strings.TrimSpace(val), "\"")
					if h, _, err := net.SplitHostPort(val); err == nil {
						val = h
					}
					hops = append(hops, val)
				}
			}
		}
	}
	hops = append(hops, r.Header.Values("X-Real-IP")...)
	for _, hop := range hops {
		hop = strings.Trim(strings.TrimSpace(hop), "[]")
		if addr, err := netip.ParseAddr(hop); err == nil && !identity.LAN(addr.Unmap()) {
			return true
		}
	}
	return false
}

func (a *App) proxyConsoleNetwork(next http.Handler, allowRemote func() bool) http.Handler {
	if a.proxyAuth != nil {
		return a.proxyAuth.Require(next, func() []netip.Prefix {
			return identity.ProxyPrefixes(a.cfg.TrustedProxyCIDRs())
		})
	}
	return lanOnly(next, a.cfg.TrustedProxyCIDRs, allowRemote)
}

func (a *App) consoleRedirect() http.Handler {
	redirect := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := "/ether/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		w.Header().Set("Referrer-Policy", "no-referrer")
		http.Redirect(w, r, target, http.StatusFound)
	})
	if a.proxyAuth != nil {
		return a.proxyConsoleNetwork(redirect, nil)
	}
	return lanOnly(redirect, a.cfg.TrustedProxyCIDRs, a.cfg.AllowRemoteConsole, a.adminRoutes.RemoteSetupAccess)
}
