package mcp

import (
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
)

// Request-boundary validation, mirroring appkit-mcp's boundary module:
// Host checks stop DNS rebinding (a hostile page resolving its own name
// to this server still sends its own Host), and a cross-origin browser
// caller must be explicitly allowed. Non-browser clients send no Origin.
//
// In Go the request URL's host comes from the Host header, so accept only
// IP literals, localhost, and explicitly configured server hostnames.
type boundaryViolation struct {
	status  int
	code    int
	message string
}

func checkBoundary(r *http.Request, base string, allowedHosts, allowedOrigins []string) *boundaryViolation {
	host := strings.ToLower(strings.TrimSpace(r.Host))
	if host == "" {
		return &boundaryViolation{status: http.StatusMisdirectedRequest, code: -32001, message: "Misdirected Request"}
	}
	if !hostAllowed(host, allowedHosts) {
		return &boundaryViolation{status: http.StatusMisdirectedRequest, code: -32001, message: "Misdirected Request"}
	}
	if origin := r.Header.Get("Origin"); origin != "" && !originAllowed(origin, base, allowedOrigins) {
		return &boundaryViolation{status: http.StatusForbidden, code: -32001, message: "Origin not allowed"}
	}
	return nil
}

func hostAllowed(hostport string, allowed []string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if host == "localhost" || net.ParseIP(host) != nil {
		return true
	}
	for _, a := range allowed {
		if strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(a), "."), host) || strings.EqualFold(strings.TrimSpace(a), hostport) {
			return true
		}
	}
	return false
}

func originAllowed(origin, base string, allowed []string) bool {
	for _, a := range allowed {
		if strings.TrimSpace(a) == origin {
			return true
		}
	}
	return sameOrigin(origin, base)
}

func requestOrigin(r *http.Request, external func(*http.Request) string) string {
	if external != nil {
		if base := external(r); base != "" {
			return base
		}
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func sameOrigin(origin, base string) bool {
	if origin == base {
		return true
	}
	// Browsers omit default ports, and OAuth clients may send the port
	// as written in their server address.
	if !clientnet.ValidOrigin(origin) || !clientnet.ValidOrigin(base) || origin == "" || base == "" {
		return false
	}
	got, _ := url.Parse(origin)
	want, _ := url.Parse(base)
	return clientnet.RequestOrigin{Scheme: got.Scheme, Host: got.Host}.CanonicalBase("") ==
		clientnet.RequestOrigin{Scheme: want.Scheme, Host: want.Host}.CanonicalBase("")
}
