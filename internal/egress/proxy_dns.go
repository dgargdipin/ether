package egress

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
)

type proxyDNSKey struct{}

var proxyDNSLogger atomic.Pointer[slog.Logger]
var proxyDNSLogged [CapPlexTV + 1]sync.Once

var outboundCategories = [...]Capability{
	CapIndexers, CapStremio, CapDebrid, CapUsenet, CapMetadata, CapLiveTV, CapExtras, CapPlexTV,
}

func proxyCategory(cap Capability) string {
	switch cap {
	case CapDebrid:
		return "debrid"
	case CapIndexers:
		return "indexers"
	case CapUsenet:
		return "usenet"
	case CapStremio:
		return "stremio"
	case CapPlugins:
		return "plugins"
	case CapLiveTV:
		return "liveTV"
	case CapMetadata:
		return "metadata"
	case CapExtras:
		return "extras"
	case CapPlexTV:
		return "plextv"
	default:
		return ""
	}
}

// SelectGuardedProxy returns the proxy and, for an explicitly configured
// source route, the category whose DNS the proxy can resolve. Ambient
// proxies and caller-supplied selectors keep the guard's address pinning.
func SelectGuardedProxy(req *http.Request, selectProxy func(*http.Request) (*url.URL, error)) (*url.URL, Capability, error) {
	var route Capability
	ctx := context.WithValue(req.Context(), proxyDNSKey{}, &route)
	proxy, err := selectProxy(req.WithContext(ctx))
	return proxy, route, err
}

func reportProxyDNS(req *http.Request, cap Capability) {
	if req == nil || req.URL == nil {
		return
	}
	if proxyCategory(cap) == "" {
		return
	}
	if route, ok := req.Context().Value(proxyDNSKey{}).(*Capability); ok {
		*route = cap
	}
}

// LogProxyDNS records the resolver location once per source category.
func LogProxyDNS(cap Capability, host string) {
	if host == "" || net.ParseIP(host) != nil {
		return
	}
	if log := proxyDNSLogger.Load(); log != nil {
		logProxyCategory(log, cap, true)
	}
}

func logProxyCategory(log *slog.Logger, cap Capability, configured bool) {
	category := proxyCategory(cap)
	if category == "" {
		return
	}
	proxyDNSLogged[cap].Do(func() {
		if !configured {
			log.Warn("Outbound proxy is not configured", "category", category)
			return
		}
		log.Info("DNS is resolved by the outbound proxy", "category", category)
	})
}
