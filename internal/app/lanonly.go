package app

import (
	"log/slog"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// lanOnly keeps the owner UI off the internet: with remote access on, the
// Plex API is reachable through the port forward, but /ether/ answers only
// loopback, private (RFC 1918/4193), link-local and CGNAT (Tailscale)
// clients. Ether binds one port, so this has to be enforced per request.
//
// Forwarded requests need a trusted proxy and an unambiguous local chain.
// allowRemote is the owner's opt-in ("Open this console from
// outside your network"); the console's own sign-in still admits only the
// owner's Plex account.
func lanOnly(log *slog.Logger, refusals *lanRefusalLogLimiter, next http.Handler, proxyCIDRs func() []string, allowRemote func() bool, exceptions ...func(*http.Request) bool) http.Handler {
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
		peer, local := clientnet.LocalClientNet(r, trusted...)
		if !local {
			for _, allows := range exceptions {
				if allows(r) {
					next.ServeHTTP(w, r)
					return
				}
			}
			if log != nil {
				if !peer.IsValid() {
					peer, _ = clientnet.PeerAddr(r)
				}
				if refusals.allow(peer) {
					log.Warn("Request refused because it came from outside your home network",
						"path", logredact.String(r.URL.Path), "peer", peer.String())
				}
			}
			http.Error(w, "The Ether console is only available on your home network. To open it from outside, turn on \"Open this console from outside your network\" under General › Server address.", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// lanRefusalLogLimiter allows one warning per address per minute.
type lanRefusalLogLimiter struct {
	mu        sync.Mutex
	last      map[netip.Addr]time.Time
	nextPrune time.Time
}

func (l *lanRefusalLogLimiter) allow(peer netip.Addr) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	cutoff := now.Add(-time.Minute)
	if !now.Before(l.nextPrune) {
		if l.last == nil {
			l.last = make(map[netip.Addr]time.Time)
		}
		for addr, loggedAt := range l.last {
			if !loggedAt.After(cutoff) {
				delete(l.last, addr)
			}
		}
		l.nextPrune = now.Add(time.Minute)
	}
	if l.last[peer].After(cutoff) {
		return false
	}
	l.last[peer] = now
	return true
}

func (a *App) lanRefusalLimiter() *lanRefusalLogLimiter {
	if a.opts.front != nil {
		return a.opts.front.lanRefusals
	}
	return &a.lanRefusals
}

func (a *App) proxyConsoleNetwork(next http.Handler, allowRemote func() bool) http.Handler {
	if a.proxyAuth != nil {
		return a.proxyAuth.Require(next, func() []netip.Prefix {
			return identity.ProxyPrefixes(a.cfg.TrustedProxyCIDRs())
		})
	}
	return lanOnly(a.log, a.lanRefusalLimiter(), next, a.cfg.TrustedProxyCIDRs, allowRemote)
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
	return lanOnly(a.log, a.lanRefusalLimiter(), redirect, a.cfg.TrustedProxyCIDRs, a.cfg.AllowRemoteConsole, a.adminRoutes.RemoteSetupAccess)
}
