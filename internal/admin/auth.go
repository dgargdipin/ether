package admin

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/braedonsaunders/ether/internal/admins"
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
	resolve := h.deps.ResolveOwnerToken
	if r.Method == http.MethodGet && r.URL.Path == "/api/stats/history" && h.deps.ResolveHistoryOwnerToken != nil {
		resolve = h.deps.ResolveHistoryOwnerToken
	}
	if resolve != nil {
		u, err := resolve(r.Context(), token)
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
		if member, ok := h.adminsAccess(r, tokenFromRequest(r)); ok {
			read := r.Method == http.MethodGet || r.Method == http.MethodHead
			if _, targeted := administratorViewerTarget(r, administratorRoutePattern(r), read); targeted && !read {
				// A viewer cannot be turned into an administrator between
				// the target check and the delegated write.
				unlock, err := h.deps.Admins.Lock(r.Context())
				if err != nil {
					writeError(w, http.StatusServiceUnavailable, "admins_unavailable", "Administrator permissions are unavailable.")
					return
				}
				defer unlock()
				current, currentOK := h.adminsAccess(r, tokenFromRequest(r))
				if !currentOK || current.id != member.id {
					writeError(w, http.StatusForbidden, "admins_forbidden", "Your administrator role doesn't allow this.")
					return
				}
				member = current
			}
			if !h.admitAdministrator(r, member.id, member.role) {
				writeError(w, http.StatusForbidden, "admins_forbidden", "Your administrator role doesn't allow this.")
				return
			}
			h.serveOwnerAPI(w, withAccess(r, Access{
				AdministratorID: member.id, SetupComplete: true,
				Admins: true, AdminsName: member.name, AdminsRole: member.role,
			}), next)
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
	// Owner marks the server owner.
	Owner   bool
	OwnerID int64
	// OwnerAPIScope is set only for scoped API credentials.
	OwnerAPIScope string
	// Admins marks an administrator; AdminsRole is what they may do.
	AdministratorID int64
	Admins          bool
	AdminsName      string
	AdminsRole      admins.Role
	SetupComplete   bool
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

// handleHealth must only inspect in-memory status. Bootstrap can require
// SQLite reads to answer questions about setup and viewer identity.
func (h *Handler) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	status := http.StatusOK
	body := map[string]any{"ok": true, "version": h.version}
	if h.deps.SQLiteHealth != nil {
		if storage := h.deps.SQLiteHealth(); storage != nil {
			body["storage"] = storage
			if storage.State == "degraded" {
				status, body["ok"] = http.StatusServiceUnavailable, false
			}
		}
	}
	writeJSON(w, status, body)
}

// handleReady reports whether this node is ready to accept new traffic.
// Unlike handleHealth (liveness), it returns 503 while draining or when the
// shared database is unavailable.
func (h *Handler) handleReady(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.deps.ReadyCheck != nil {
		if ready, reason := h.deps.ReadyCheck(r.Context()); !ready {
			body := map[string]any{"ok": false, "version": h.version}
			if reason != "" {
				body["reason"] = reason
			}
			writeJSON(w, http.StatusServiceUnavailable, body)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": h.version})
}

// handleBootstrap is intentionally public and minimal: version, whether
// setup is complete, and whether the caller will need a token. It carries
// no secrets and no configuration.
func (h *Handler) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	cfg := h.deps.Config.Get()
	token := tokenFromRequest(r)
	authRequired := h.setupClosed(r)
	setupAccess := h.setupAccess(r, authRequired)
	member, isAdmins := h.adminsAccess(r, token)
	owner, ownerID := h.ownerAccess(r, token)
	ownerOrSetup := owner || setupAccess
	authed := ownerOrSetup || isAdmins
	var adminsInfo any
	if isAdmins {
		adminsInfo = map[string]any{"id": member.id, "name": member.name, "role": member.role}
	}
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
	if ownerOrSetup {
		debridDefaultURLs = config.EnvDebridDefaultURLs()
		sourcesFile = cfg.SourceFileLocks()
	}
	environmentLocks := h.deps.Config.EnvironmentLocks()
	if config.HomeNetworkCollectionsEnvironmentSet() {
		environmentLocks["personalize.homeNetworkCollections"] = config.HomeNetworkCollectionsEnv
	}
	if config.EnvPlexClaimSet() && !cfg.Plex.Claimed {
		environmentLocks["plex.claimCode"] = config.PlexClaimEnv
	}
	viewerSignInMethods := signInMethods
	if !plex && h.deps.SignIn != nil && h.deps.PlexOwnerConfigured != nil && h.deps.PlexOwnerConfigured() {
		signInMethods = append(signInMethods, "plex")
	}
	payload := map[string]any{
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
		"admins":              adminsInfo,
	}
	if owner && ownerID > 0 && cfg.SetupComplete && h.deps.IdentityGrants != nil {
		payload["ownerApiTokens"] = true
	}
	if (authed || !authRequired) && h.deps.HasSeasons != nil && h.deps.HasSeasons(r.Context()) {
		payload["hasSeasons"] = true
	}
	writeJSON(w, http.StatusOK, payload)
}

func (h *Handler) proxyPrefixes() []netip.Prefix {
	return identity.ProxyPrefixes(h.deps.Config.TrustedProxyCIDRs())
}

// setupClosed closes tokenless access immediately once a local owner exists,
// while leaving Plex's existing claim wizard behavior unchanged.
func (h *Handler) setupClosed(r *http.Request) bool {
	cfg := h.deps.Config.Get()
	return cfg.SetupComplete || cfg.Plex.SetupOwnerRetained || (h.deps.LocalOwnerConfigured != nil && h.deps.LocalOwnerConfigured(r.Context()))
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
