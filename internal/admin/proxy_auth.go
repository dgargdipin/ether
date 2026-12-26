package admin

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path"
	"strings"

	"github.com/braedonsaunders/ether/internal/identity"
	"golang.org/x/net/http/httpguts"
)

// ProxyAuth holds the process-level console proxy policy. An incomplete
// configuration stays enabled and denies owner-console traffic.
type ProxyAuth struct {
	header string
	digest [sha256.Size]byte
	valid  bool
}

func LoadProxyAuth(log *slog.Logger) *ProxyAuth {
	header, hasHeader := os.LookupEnv("ETHER_PROXY_AUTH_HEADER")
	filename, hasFile := os.LookupEnv("ETHER_PROXY_AUTH_SECRET_FILE")
	secret, hasSecret := os.LookupEnv("ETHER_PROXY_AUTH_SECRET")
	if !hasHeader && !hasFile && !hasSecret {
		return nil
	}
	header = strings.TrimSpace(header)
	p := &ProxyAuth{header: http.CanonicalHeaderKey(header)}
	if err := p.load(filename, hasFile, secret); err != nil {
		if log == nil {
			log = slog.Default()
		}
		log.Error("proxy authentication is configured but owner console access is blocked", "err", err)
	}
	return p
}

func (p *ProxyAuth) load(filename string, hasFile bool, secret string) error {
	if hasFile {
		data, err := os.ReadFile(filename)
		if err != nil {
			return fmt.Errorf("read ETHER_PROXY_AUTH_SECRET_FILE: %w", err)
		}
		secret = string(data)
	}
	if !httpguts.ValidHeaderFieldName(p.header) {
		return fmt.Errorf("ETHER_PROXY_AUTH_HEADER must be a valid header name")
	}
	secret = strings.TrimSpace(secret)
	if secret == "" || !httpguts.ValidHeaderFieldValue(secret) {
		return fmt.Errorf("proxy authentication secret must be a non-empty HTTP header value")
	}
	p.digest, p.valid = sha256.Sum256([]byte(secret)), true
	return nil
}

// Admit consumes the configured header so downstream handlers cannot use
// a value supplied by an untrusted peer. Only explicitly listed peers qualify.
func (p *ProxyAuth) Admit(r *http.Request, trusted []netip.Prefix) bool {
	if p == nil {
		return false
	}
	values := r.Header.Values(p.header)
	r.Header.Del(p.header)
	if !p.valid || len(values) != 1 {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	for _, prefix := range trusted {
		if prefix.Contains(ip.Unmap().WithZone("")) {
			value := sha256.Sum256([]byte(values[0]))
			return subtle.ConstantTimeCompare(value[:], p.digest[:]) == 1
		}
	}
	return false
}

// ViewerConsolePath identifies the portal and shared files needed to load it.
func ViewerConsolePath(p string) bool {
	return strings.HasPrefix(p, "/ether/") && viewerConsolePath(strings.TrimPrefix(p, "/ether"))
}

func viewerConsolePath(p string) bool {
	if p != path.Clean(p) {
		return false
	}
	switch p {
	case "/me", "/me/apps", "/me/account", "/me/help":
		return true
	}
	return p == "/api/me" || strings.HasPrefix(p, "/api/me/") ||
		p == "/api/bootstrap" || p == "/favicon.svg" || strings.HasPrefix(p, "/assets/")
}

func (h *Handler) admitProxyConsole(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	if (r.URL.Path == "/api/health" || r.URL.Path == "/api/ready") && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		return r, true
	}
	p := h.deps.ProxyAuth
	apiAfterSetup := strings.HasPrefix(r.URL.Path, "/api/") && h.deps.Config.Read().SetupComplete
	required := apiAfterSetup && h.deps.Config.OperatorPolicy().ConsoleProxyKeyRequired()
	if p == nil && !required {
		return r, true
	}
	w.Header().Set("Cache-Control", "no-store")
	r = r.Clone(r.Context())
	admitted := p.Admit(r, h.proxyPrefixes())
	if admitted {
		return markProxyAuthenticated(r), true
	}
	if viewerConsolePath(r.URL.Path) {
		if !required {
			return r, true
		}
		if owner, _ := h.ownerAccess(r, tokenFromRequest(r)); !owner {
			return r, true
		}
	}
	if !required && p != nil && p.valid && apiAfterSetup {
		if identity.IsOwnerAPICredential(tokenFromRequest(r)) {
			return r, true // The owner API validates the credential before dispatch.
		}
		if owner, id := h.ownerAccess(r, tokenFromRequest(r)); owner {
			return withAccess(r, Access{Owner: true, OwnerID: id, SetupComplete: true}), true
		}
	}
	writeError(w, http.StatusForbidden, "proxy_auth_required", "The configured reverse proxy must authenticate this request.")
	return r, false
}

type proxyAdmittedKey struct{}

func markProxyAuthenticated(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), proxyAdmittedKey{}, true))
}

func ProxyAuthenticated(r *http.Request) bool {
	admitted, _ := r.Context().Value(proxyAdmittedKey{}).(bool)
	return admitted
}

// Require protects console routes that live outside the admin API.
func (p *ProxyAuth) Require(next http.Handler, prefixes func() []netip.Prefix) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.Clone(r.Context())
		if p.Admit(r, prefixes()) {
			w.Header().Set("Cache-Control", "no-store")
			next.ServeHTTP(w, markProxyAuthenticated(r))
			return
		}
		if ViewerConsolePath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeError(w, http.StatusForbidden, "proxy_auth_required", "The configured reverse proxy must authenticate this request.")
	})
}
