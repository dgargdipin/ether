package admin

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
	"github.com/braedonsaunders/ether/internal/identity"
)

// tokenFromRequest extracts the owner credential from headers. Cookies are
// never consulted (CSRF posture). Query strings are never consulted either,
// so tokens stay out of access logs.
func tokenFromRequest(r *http.Request) string {
	if t := strings.TrimSpace(r.Header.Get("X-Plex-Token")); t != "" {
		return t
	}
	if t := strings.TrimSpace(r.Header.Get("X-Ether-Admin-Token")); t != "" {
		return t
	}
	if a := strings.TrimSpace(r.Header.Get("Authorization")); a != "" {
		if rest, ok := authhdr.Bearer(a); ok {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

func (h *Handler) isOwner(r *http.Request, token string) bool {
	owner, _ := h.ownerAccess(r, token)
	return owner
}

func (h *Handler) ownerAccess(r *http.Request, token string) (bool, int64) {
	if token == "" {
		return false, 0
	}
	if h.deps.IdentityGrants != nil {
		u, err := h.deps.IdentityGrants.Resolve(r.Context(), "owner", token)
		if err == nil {
			return u.IsOwner, u.ID
		}
	}
	if core.IsGrantCredential(token) {
		return false, 0
	}
	if h.deps.ResolveOwnerToken != nil {
		u, err := h.deps.ResolveOwnerToken(r.Context(), token)
		if err != nil || u == nil {
			return false, 0
		}
		return u.IsOwner, u.ID
	}
	return h.deps.IsOwnerToken != nil && h.deps.IsOwnerToken(r.Context(), token), 0
}

// isLocalOrLAN classifies the real client behind a trusted proxy.
func isLocalOrLAN(r *http.Request, trusted ...netip.Prefix) bool {
	ip, _ := identity.ClientNet(r, trusted...)
	return ip.IsValid() && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

// localSetupHosts are DNS suffixes that only resolve on the local network.
var localSetupHosts = []string{".local", ".lan", ".home", ".home.arpa", ".internal", ".localdomain", ".plex.direct"}

// localHost reports whether the Host the browser addressed is an IP
// literal, localhost, a single-label LAN name ("nas") or a name under a
// local-only suffix. Tokenless setup access is limited to such hosts: a web
// page on any public domain can re-point that domain at this server's LAN
// address (DNS rebinding) and then drive the setup API from the owner's
// browser as a same-origin, LAN-peer request.
func localHost(r *http.Request) bool {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	if host == "" {
		return false
	}
	if net.ParseIP(host) != nil || host == "localhost" || strings.HasSuffix(host, ".localhost") || !strings.Contains(host, ".") {
		return true
	}
	for _, s := range localSetupHosts {
		if strings.HasSuffix(host, s) {
			return true
		}
	}
	return false
}

// SetupOpen is setupOpen for handlers outside the admin API (a failed
// start's recovery page): whether r gets tokenless local-network access
// to a server whose setup is not complete.
func SetupOpen(setupComplete bool, r *http.Request, trusted ...netip.Prefix) bool {
	return setupOpen(setupComplete, r, trusted...)
}

// setupOpen reports whether r gets tokenless access: setup is not complete
// and the browser is on the local network, addressing this server by a
// local name.
func setupOpen(cfgSetupComplete bool, r *http.Request, trusted ...netip.Prefix) bool {
	if cfgSetupComplete || !localHost(r) {
		return false
	}
	// If a forwarding peer loses trust (including during DNS refresh), its
	// own LAN address is not evidence that the visitor is local.
	hasForwardedClient := len(r.Header.Values("X-Forwarded-For")) > 0 ||
		len(r.Header.Values("Forwarded")) > 0 || len(r.Header.Values("X-Real-IP")) > 0
	if hasForwardedClient && !identity.TrustedPeer(r, trusted...) {
		return false
	}
	if !hasForwardedClient && len(trusted) > 0 {
		// An explicitly configured proxy with no client address is not
		// evidence that the visitor is on the LAN.
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if peer, parseErr := netip.ParseAddr(host); err == nil && parseErr == nil {
			for _, prefix := range trusted {
				if prefix.Contains(peer.Unmap().WithZone("")) {
					return false
				}
			}
		}
	}
	return isLocalOrLAN(r, trusted...)
}

// setupAccess is shared by bootstrap, the claim endpoint and protected APIs.
func (h *Handler) setupAccess(r *http.Request, closed bool) bool {
	if closed {
		return false
	}
	if h.deps.ProxyAuth != nil {
		return ProxyAuthenticated(r)
	}
	return h.deps.SetupCode.hasSession(r) || setupOpen(false, r, h.proxyPrefixes()...)
}

// requireAuth implements the admin access policy:
//
//   - A valid owner token always passes, from anywhere.
//   - Before setup closes, setupAccess also admits the configured proxy,
//     a redeemed setup code, or a LAN client on a local hostname.
//   - After setup is closed, a valid owner credential is mandatory.
//   - Mutating requests additionally must pass the CSRF header check.
func (h *Handler) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return requireCSRF(func(w http.ResponseWriter, r *http.Request) {
		if access, ok := RequestAccess(r.Context()); ok && access.Owner {
			h.serveOwnerAPI(w, r, next)
			return
		}
		if owner, id := h.ownerAccess(r, tokenFromRequest(r)); owner {
			setupComplete := h.deps.Config.Read().SetupComplete
			h.serveOwnerAPI(w, withAccess(r, Access{Owner: true, OwnerID: id, SetupComplete: setupComplete}), next)
			return
		}
		if !h.setupClosed(r) {
			trusted := h.proxyPrefixes()
			if h.setupAccess(r, false) {
				next.ServeHTTP(w, withAccess(r, Access{SetupPlayback: ProxyAuthenticated(r) || h.deps.SetupCode.hasSession(r) || setupPlaybackHost(r)}))
				return
			}
			if !localHost(r) && isLocalOrLAN(r, trusted...) {
				writeError(w, http.StatusForbidden, "setup_local_host", "open setup at this server's IP address or local hostname (for example http://192.168.1.10:32400/ether/) until it is complete")
				return
			}
			writeError(w, http.StatusForbidden, "setup_local_only", "setup is only available from the local network until it is complete")
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="ether-admin"`)
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in with an owner account")
	})
}

// Access is how requireAuth admitted a request: with a validated owner
// token, or (Owner false) through tokenless local-network setup access.
type Access struct {
	Owner         bool
	OwnerID       int64
	SetupComplete bool
	// SetupPlayback is narrower than setup-page access; it excludes DNS suffixes.
	SetupPlayback bool
}

type accessKey struct{}

func withAccess(r *http.Request, a Access) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), accessKey{}, a))
}

// RequestAccess reports how the admin API admitted the request whose
// context is ctx. Protected routes set it after checking owner credentials
// or setup access, so extensions can require an owner or a finished setup.
func RequestAccess(ctx context.Context) (a Access, ok bool) {
	a, ok = ctx.Value(accessKey{}).(Access)
	return a, ok
}

func (h *Handler) portalSignInMethods(plexClaimed bool) (local, plex bool) {
	return h.deps.LocalIdentity != nil && h.deps.IdentityGrants != nil && h.deps.IdentityLimiter != nil,
		h.deps.SignIn != nil && plexClaimed
}

// handleBootstrap is intentionally public and minimal: version, whether
// setup is complete, and whether the caller will need a token. It carries
// no secrets and no configuration.
func (h *Handler) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	cfg := h.deps.Config.Get()
	token := tokenFromRequest(r)
	authRequired := h.setupClosed(r)
	setupAccess := h.setupAccess(r, authRequired)
	authed := h.isOwner(r, token) || setupAccess
	local, plex := h.portalSignInMethods(cfg.Plex.Claimed)
	signInMethods := []string{}
	if local {
		signInMethods = append(signInMethods, "local")
	}
	if plex {
		signInMethods = append(signInMethods, "plex")
	}
	var debridDefaultURLs map[string]config.DebridDefaultURL
	var sourcesFile config.SourceFileLocks
	if authed {
		debridDefaultURLs = config.EnvDebridDefaultURLs()
		sourcesFile = cfg.SourceFileLocks()
	}
	environmentLocks := h.deps.Config.EnvironmentLocks()
	if config.EnvPlexClaimSet() && !cfg.Plex.Claimed {
		environmentLocks["plex.claimCode"] = config.PlexClaimEnv
	}
	viewerSignInMethods := signInMethods
	if !plex && h.deps.SignIn != nil && h.deps.PlexOwnerConfigured != nil && h.deps.PlexOwnerConfigured() {
		signInMethods = append(signInMethods, "plex")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                  true,
		"version":             h.version,
		"setupComplete":       cfg.SetupComplete,
		"ownerConfigured":     h.deps.OwnerConfigured != nil && h.deps.OwnerConfigured(r.Context()),
		"authenticated":       authed,
		"authRequired":        authRequired,
		"signInMethods":       signInMethods,
		"ownerResetAvailable": !authed && h.deps.OwnerResetAvailable != nil && h.deps.OwnerResetAvailable(r),
		"viewerSignInMethods": viewerSignInMethods,
		"serverName":          cfg.Server.FriendlyName,
		"startupAnimation":    cfg.Server.StartupAnimation,
		"plexEnabled":         cfg.Frontends == nil || cfg.Frontends["plex"].Enabled,
		"proxyAuthEnabled":    h.deps.ProxyAuth != nil,
		"setupCodeRequired":   !authed && h.setupCodeAvailable(r),
		"capabilities":        h.deps.Config.OperatorPolicy().Capabilities(),
		"environmentLocks":    environmentLocks,
		"locked":              h.environmentLockedSettings(),
		"sourcesFile":         sourcesFile,
		"setupPresets":        h.deps.Config.OperatorPolicy().SetupPresets(),
		"debridKinds":         h.deps.Config.OperatorPolicy().DebridKinds(),
		"debridDefaultUrls":   debridDefaultURLs,
	})
}

func (h *Handler) proxyPrefixes() []netip.Prefix {
	return identity.ProxyPrefixes(h.deps.Config.TrustedProxyCIDRs())
}

// setupClosed closes tokenless access immediately once a local owner exists,
// while leaving Plex's existing claim wizard behavior unchanged.
func (h *Handler) setupClosed(r *http.Request) bool {
	return h.deps.Config.Get().SetupComplete || (h.deps.LocalOwnerConfigured != nil && h.deps.LocalOwnerConfigured(r.Context()))
}

// setupPlaybackHost narrows existing setup admission for the temporary source
// principal; setup pages retain their established local suffix policy.
func setupPlaybackHost(r *http.Request) bool {
	if !localHost(r) {
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	return net.ParseIP(host) != nil || host == "localhost" || strings.HasSuffix(host, ".localhost") || !strings.Contains(host, ".")
}
