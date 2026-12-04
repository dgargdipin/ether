package app

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
)

const ownerCodeTTL = 15 * time.Minute
const ownerCodeCooldown = time.Minute

// ownerConsoleReset keeps running-server codes separate from backup restore
// authorization. All mutable state is protected by codes.mu.
type ownerConsoleReset struct {
	codes  *recovery
	app    *App
	local  *identity.Local
	grants *identity.Grants

	nextCode   time.Time
	codeUntil  time.Time
	token      string
	tokenUntil time.Time
	owner      identity.OwnerCredential
}

func (s *ownerConsoleReset) direct(r *http.Request) bool {
	if s.app.proxyAuth != nil || admin.ProxyAuthenticated(r) || proxied(r) ||
		r.Header.Get("Via") != "" || r.Header.Get("X-Forwarded-Port") != "" {
		return false
	}
	// Require a local address in the browser as well as at the socket, so
	// a reverse proxy passing through a public Host cannot expose recovery.
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	if !strings.EqualFold(host, "localhost") {
		addr, err := netip.ParseAddr(strings.Trim(host, "[]"))
		if err != nil || !identity.LAN(addr.Unmap()) {
			return false
		}
	}
	peer, local := identity.ClientNet(r)
	if !local {
		return false
	}
	for _, p := range identity.ProxyPrefixes(s.app.cfg.TrustedProxyCIDRs()) {
		if p.Contains(peer.Unmap()) {
			return false
		}
	}
	return true
}

func (s *ownerConsoleReset) available(r *http.Request) bool {
	if !s.direct(r) {
		return false
	}
	_, exists, err := identity.OwnerLocalCredential(r.Context(), s.app.db)
	return err == nil && exists
}

func (s *ownerConsoleReset) serve(w http.ResponseWriter, r *http.Request) {
	if !s.direct(r) {
		recoveryError(w, 403, "forbidden", "Open Ether directly using its local address to reset your sign-in.")
		return
	}
	action := r.PathValue("action")
	if action != "request" && action != "verify" && action != "complete" {
		http.NotFound(w, r)
		return
	}
	if !s.codes.admit(action+":"+s.codes.clientKey(r, nodeFacts{}), "", false) {
		recoveryError(w, 429, "rate_limit", "Too many attempts. Try again later.")
		return
	}
	switch action {
	case "request":
		s.request(w, r)
	case "verify":
		s.verify(w, r)
	case "complete":
		s.complete(w, r)
	}
}

func (s *ownerConsoleReset) request(w http.ResponseWriter, r *http.Request) {
	s.codes.mu.Lock()
	defer s.codes.mu.Unlock()
	now := s.codes.now()
	if now.Before(s.nextCode) {
		recoveryError(w, 429, "rate_limit", "Wait a minute before requesting another recovery code.")
		return
	}
	_, exists, err := identity.OwnerLocalCredential(r.Context(), s.app.db)
	if err != nil || !exists {
		recoveryError(w, 404, "unavailable", "Local owner recovery is unavailable.")
		return
	}
	s.nextCode = now.Add(ownerCodeCooldown)
	code := generateRecoveryCode()
	if err := writeRecoveryCode(s.codes.dataDir, "Ether owner recovery code (valid once, for 15 minutes):", code); err != nil {
		s.app.log.Warn("could not write owner recovery code", "err", err)
		recoveryError(w, 500, "unavailable", "Could not write the recovery code to the data directory.")
		return
	}
	s.codes.code, s.codeUntil = code, now.Add(ownerCodeTTL)
	// Send the code only to the host logger. HTTP log downloads scrub this
	// attribute by name and the in-memory console log never receives it.
	logRecoveryCode(r.Context(), s.codes.log, "Enter this one-time code on the console sign-in page to reset the owner password", code, filepath.Join(s.codes.dataDir, recoveryCodeFile))
	recoveryJSON(w, 200, map[string]bool{"ok": true})
}

func (s *ownerConsoleReset) verify(w http.ResponseWriter, r *http.Request) {
	var body struct{ Code string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil {
		recoveryError(w, 400, "invalid", "Enter the recovery code.")
		return
	}
	s.codes.mu.Lock()
	defer s.codes.mu.Unlock()
	now := s.codes.now()
	if !now.Before(s.codeUntil) || !matchesRecoveryCode(s.codes.code, body.Code) {
		recoveryError(w, 401, "invalid_code", "This recovery code is incorrect, expired, or already used.")
		return
	}
	owner, exists, err := identity.OwnerLocalCredential(r.Context(), s.app.db)
	if err != nil || !exists {
		recoveryError(w, 404, "unavailable", "Local owner recovery is unavailable.")
		return
	}
	s.codes.code = ""
	_ = os.Remove(filepath.Join(s.codes.dataDir, recoveryCodeFile))
	s.owner, s.token, s.tokenUntil = owner, "ether-recovery-"+rand.Text(), now.Add(recoveryTokenTTL)
	recoveryJSON(w, 200, map[string]string{"token": s.token, "username": owner.Username})
}

func (s *ownerConsoleReset) complete(w http.ResponseWriter, r *http.Request) {
	var body struct{ Token, Username, Password string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body); err != nil {
		recoveryError(w, 400, "invalid", "Enter a username and password.")
		return
	}
	s.codes.mu.Lock()
	defer s.codes.mu.Unlock()
	if s.token == "" || !s.codes.now().Before(s.tokenUntil) ||
		subtle.ConstantTimeCompare([]byte(body.Token), []byte(s.token)) != 1 {
		recoveryError(w, 401, "expired", "This reset session has expired. Request a new recovery code.")
		return
	}
	if len(body.Password) < identity.MinPasswordLength {
		recoveryError(w, 400, "invalid", "Password must be at least 12 characters.")
		return
	}
	owner := s.owner
	if err := s.local.ReplaceOwnerCredential(r.Context(), owner, body.Username, body.Password); err != nil {
		recoveryError(w, 400, "invalid", "Could not save the credentials. Check that the username is valid and unused.")
		return
	}
	s.token, s.owner = "", identity.OwnerCredential{}
	s.app.refreshOwnerMirror(r.Context())
	token, err := s.grants.IssueOwnerLogin(r.Context(), owner.ViewerID, &owner.IdentityID, "owner", core.Device{Client: "Ether browser"})
	if err != nil {
		recoveryError(w, 500, "sign_in", "Password updated. Return to sign-in and use your new credentials.")
		return
	}
	recoveryJSON(w, 200, map[string]string{"token": token})
}
