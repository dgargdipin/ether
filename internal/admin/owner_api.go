package admin

import (
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/identity"
)

const (
	ownerAPIAttempts = 30
	ownerAPIPeers    = 4096
	ownerAPIWindow   = time.Minute
)

type ownerAPILimiter struct {
	mu        sync.Mutex
	peers     map[netip.Prefix]authBucket
	nextSweep time.Time
}

// reserve counts in-flight checks against the limit. A successful check
// returns its own slot, leaving failed attempts charged for the window.
func (l *ownerAPILimiter) reserve(ip netip.Addr, now time.Time) (func(), bool) {
	if !ip.IsValid() {
		return nil, false
	}
	ip = ip.Unmap().WithZone("")
	bits := 64
	if ip.Is4() {
		bits = 32
	}
	key := netip.PrefixFrom(ip, bits).Masked()

	l.mu.Lock()
	defer l.mu.Unlock()
	if !now.Before(l.nextSweep) {
		for peer, bucket := range l.peers {
			if !now.Before(bucket.until) {
				delete(l.peers, peer)
			}
		}
		l.nextSweep = now.Add(ownerAPIWindow)
	}
	bucket, exists := l.peers[key]
	if !exists && len(l.peers) >= ownerAPIPeers {
		return nil, false
	}
	if !now.Before(bucket.until) {
		bucket = authBucket{until: now.Add(ownerAPIWindow)}
	}
	if bucket.count >= ownerAPIAttempts {
		return nil, false
	}
	bucket.count++
	if l.peers == nil {
		l.peers = make(map[netip.Prefix]authBucket)
	}
	l.peers[key] = bucket

	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		current := l.peers[key]
		if current.until != bucket.until {
			return
		}
		if current.count == 1 {
			delete(l.peers, key)
		} else {
			current.count--
			l.peers[key] = current
		}
	}, true
}

func (h *Handler) admitOwnerAPI(w http.ResponseWriter, r *http.Request) *http.Request {
	token := tokenFromRequest(r)
	// Preserve normal header precedence without accepting the Plex header
	// as a transport for Ether owner API tokens.
	if strings.TrimSpace(r.Header.Get("X-Plex-Token")) != "" || h.deps.IdentityGrants == nil || !h.deps.Config.Read().SetupComplete {
		ownerAPIUnauthorized(w)
		return nil
	}
	ip, _ := identity.ClientNet(r, h.proxyPrefixes()...)
	release, allowed := h.ownerAPILimit.reserve(ip, time.Now())
	if !allowed {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "owner_api_rate_limited", "Too many token attempts. Try again in a minute.")
		return nil
	}
	viewer, scope, err := h.deps.IdentityGrants.ResolveOwnerAPI(r.Context(), token)
	if err != nil {
		ownerAPIUnauthorized(w)
		return nil
	}
	release()
	r = withAccess(r, Access{Owner: true, OwnerID: viewer.ID, OwnerAPIScope: scope, SetupComplete: true})
	return route.WithGate(r, allowOwnerAPIRoute)
}

func ownerAPIUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="ether-admin"`)
	writeError(w, http.StatusUnauthorized, "owner_api_unauthorized", "The API token is invalid or has expired.")
}

func ownerAPIForbidden(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, "owner_api_forbidden", "This API token does not have access to this operation.")
}

func ownerAPIMount(h http.Handler) http.Handler {
	if _, guarded := route.Selects(h); guarded {
		return h
	}
	if mux, ok := h.(*http.ServeMux); ok {
		return route.GuardMux(mux)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if access, _ := RequestAccess(r.Context()); access.OwnerAPIScope != "" {
			ownerAPIForbidden(w)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (h *Handler) handleOwnerAPITokens(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner || access.OwnerID <= 0 || !access.SetupComplete || access.OwnerAPIScope != "" {
		writeError(w, http.StatusForbidden, "owner_required", "Sign in as the owner to manage API tokens.")
		return
	}
	grants := h.deps.IdentityGrants
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		tokens, err := grants.ListOwnerAPI(r.Context(), access.OwnerID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "owner_api_list_failed", "Could not load API tokens.")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"tokens": tokens})
	case http.MethodPost:
		if h.deps.OwnerAPIReady != nil {
			if err := h.deps.OwnerAPIReady(r.Context()); err != nil {
				writeError(w, http.StatusServiceUnavailable, "owner_api_not_ready", "Could not check that every server in the cluster supports API tokens.")
				return
			}
		}
		h.createOwnerAPIToken(w, r, access.OwnerID)
	case http.MethodDelete:
		id := r.PathValue("id")
		if len(id) != 64 {
			writeError(w, http.StatusNotFound, "owner_api_not_found", "This API token is no longer active.")
			return
		}
		ok, err := grants.RevokeSurface(r.Context(), access.OwnerID, identity.SurfaceOwnerAPI, id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "owner_api_revoke_failed", "Could not revoke the API token.")
			return
		}
		if !ok {
			writeError(w, http.StatusNotFound, "owner_api_not_found", "This API token is no longer active.")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (h *Handler) createOwnerAPIToken(w http.ResponseWriter, r *http.Request, ownerID int64) {
	var input struct {
		Name    string `json:"name"`
		Scope   string `json:"scope"`
		Expires int64  `json:"expiresAt"`
	}
	if err := decodeLoginJSON(w, r, &input); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", "Enter a name, access level and expiry date.")
		return
	}
	if input.Expires <= 0 {
		writeError(w, http.StatusBadRequest, "owner_api_expiry", "Choose an expiry date in the future.")
		return
	}
	token, record, err := h.deps.IdentityGrants.IssueOwnerAPI(r.Context(), ownerID, input.Name, input.Scope, time.UnixMilli(input.Expires))
	switch {
	case errors.Is(err, identity.ErrOwnerAPIExpiry):
		writeError(w, http.StatusBadRequest, "owner_api_expiry", "Choose an expiry date in the future.")
	case errors.Is(err, identity.ErrOwnerAPIName):
		writeError(w, http.StatusBadRequest, "owner_api_name", "Enter a name with 1 to 64 characters.")
	case errors.Is(err, identity.ErrOwnerAPIScope):
		writeError(w, http.StatusBadRequest, "owner_api_scope", "Choose an access level.")
	case errors.Is(err, core.ErrUnauthorized):
		writeError(w, http.StatusForbidden, "owner_required", "Sign in as the owner to manage API tokens.")
	case err != nil:
		writeError(w, http.StatusInternalServerError, "owner_api_create_failed", "Could not create an API token.")
	default:
		setAuditNote(r, "", map[string]any{"scope": record.Scope, "expiresAt": record.Expires})
		writeJSON(w, http.StatusCreated, map[string]any{"token": token, "record": record})
	}
}
