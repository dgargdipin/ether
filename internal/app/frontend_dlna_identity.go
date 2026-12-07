package app

import (
	"context"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/identity"
)

// lanViewer shares the DLNA trust rule across credential-free LAN surfaces.
// Every surface requires its own explicit viewer selection; there is no owner fallback.
func (a *App) lanViewer(ctx context.Context, req *http.Request, settings frontend.Settings) (*core.Viewer, error) {
	trusted := a.trustedProxyPrefixes()
	_, lan := identity.ClientNet(req, trusted...)
	forwarded := len(req.Header.Values("X-Forwarded-For")) > 0 || len(req.Header.Values("Forwarded")) > 0 || len(req.Header.Values("X-Real-IP")) > 0
	if !lan || (forwarded && !identity.TrustedPeer(req, trusted...)) || forwardedFromOutside(req) {
		return nil, core.ErrUnauthorized
	}
	value, ok := settings["viewerId"].(float64)
	if !ok || math.IsNaN(value) || math.IsInf(value, 0) || value < 1 || value > 9007199254740991 || math.Trunc(value) != value {
		return nil, core.ErrUnauthorized
	}
	viewer, err := a.users.ActiveUser(ctx, int64(value))
	if err != nil || viewer == nil || viewer.ID != int64(value) {
		return nil, core.ErrUnauthorized
	}
	return viewer, nil
}

// plexLANViewer authenticates only direct LAN requests using the current viewer policy.
func (a *App) plexLANViewer(ctx context.Context, req *http.Request, settings frontend.Settings) (*core.Viewer, error) {
	id, ok := settings["viewerId"].(float64)
	if !ok || !validPlexLANViewerID(id) || !a.directPlexLAN(req) {
		return nil, core.ErrUnauthorized
	}
	viewer, err := a.users.PolicyUser(ctx, int64(id))
	if err != nil || viewer == nil || viewer.IsOwner {
		return nil, core.ErrUnauthorized
	}
	return viewer, nil
}

func validPlexLANViewerID(id float64) bool {
	return id >= 1 && id <= 9007199254740991 && math.Trunc(id) == id
}

func (a *App) directPlexLAN(r *http.Request) bool {
	trusted := a.trustedProxyPrefixes()
	_, lan := identity.ClientNet(r, trusted...)
	if !lan || identity.TrustedPeer(r, trusted...) || r.URL.IsAbs() ||
		!sameOriginRequest(r) || strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
		return false
	}
	for name := range r.Header {
		name = strings.ToLower(name)
		switch name {
		case "forwarded", "via", "x-real-ip", "x-client-ip", "true-client-ip", "cf-connecting-ip",
			"x-plex-relay", "x-plex-relayed", "x-ether-delivery-hop":
			return false
		}
		if strings.HasPrefix(name, "x-forwarded-") {
			return false
		}
	}

	// Require a LAN destination too. A public hostname can arrive from a
	// private peer, for example through hairpin NAT or a reverse proxy.
	host := clientnet.SanitizeHost(r.Host)
	target, err := url.Parse("http://" + host)
	if err != nil || target.Hostname() == "" {
		return false
	}
	name := strings.TrimSuffix(strings.ToLower(target.Hostname()), ".")
	dst, err := netip.ParseAddr(name)
	if err != nil {
		ip, _, ok := clientnet.ParsePlexDirectHost(name)
		if !ok {
			return false
		}
		dst, _ = netip.AddrFromSlice(ip)
	}
	if !identity.LAN(dst.Unmap()) {
		return false
	}
	plex := a.cfg.Read().Plex
	for _, published := range append(validPlexCustomURLs(plex.EffectiveCustomURLs()), plex.EffectivePublicHost()) {
		if !strings.Contains(published, "://") {
			published = "http://" + published
		}
		if u, err := url.Parse(published); err == nil && strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), name) {
			return false
		}
	}
	return true
}
