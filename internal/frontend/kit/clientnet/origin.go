package clientnet

import (
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// RequestOrigin describes the scheme, host, and optional reverse-proxy prefix
// a client used to reach Ether on an HTTP request.
type RequestOrigin struct {
	Scheme  string // "http" or "https"
	Host    string // sanitized host or host:port
	Prefix  string // sanitized X-Forwarded-Prefix ("" or "/foo/bar", never trailing slash)
	Proxied bool   // true when trusted X-Forwarded-{Proto,Host,Prefix} headers were applied
}

// Origin derives the client-visible origin for r. Forwarded headers
// (X-Forwarded-Proto, X-Forwarded-Host, X-Forwarded-Prefix) are honoured only
// when the direct connecting peer is loopback or within trusted.
func Origin(r *http.Request, trusted ...netip.Prefix) (RequestOrigin, bool) {
	if r == nil {
		return RequestOrigin{}, false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := SanitizeHost(r.Host)
	prefix := ""
	proxied := false
	if TrustedPeer(r, trusted...) {
		if len(r.Header.Values("X-Forwarded-Host")) > 0 {
			host = ForwardedHost(r)
			proxied = true
		}
		if fp := ForwardedProto(r); fp == "http" || fp == "https" {
			scheme = fp
			proxied = true
		}
		if fx := ForwardedPrefix(r); fx != "" {
			prefix = fx
			proxied = true
		}
	}
	if host == "" {
		return RequestOrigin{}, false
	}
	return RequestOrigin{
		Scheme:  scheme,
		Host:    host,
		Prefix:  prefix,
		Proxied: proxied,
	}, true
}

// BaseURL returns "scheme://host[+prefix]" without a trailing slash, combining
// any trusted X-Forwarded-Prefix with mountPrefix without duplicating an
// already-present trailing mount segment.
func (o RequestOrigin) BaseURL(mountPrefix string) string {
	if o.Scheme == "" || o.Host == "" {
		return ""
	}
	u := url.URL{
		Scheme: o.Scheme,
		Host:   o.Host,
		Path:   JoinPrefix(o.Prefix, mountPrefix),
	}
	return strings.TrimRight(u.String(), "/")
}

// CanonicalBase returns BaseURL normalized for deduplication: lowercased host
// and omitted redundant default ports (:80 for http, :443 for https).
func (o RequestOrigin) CanonicalBase(mountPrefix string) string {
	if o.Scheme == "" || o.Host == "" {
		return ""
	}
	scheme := strings.ToLower(o.Scheme)
	host := o.Host
	if h, p, err := net.SplitHostPort(host); err == nil {
		h = strings.ToLower(strings.Trim(h, "[]"))
		if (scheme == "http" && p == "80") || (scheme == "https" && p == "443") {
			if strings.Contains(h, ":") {
				host = "[" + h + "]"
			} else {
				host = h
			}
		} else {
			host = net.JoinHostPort(h, p)
		}
	} else {
		host = strings.ToLower(host)
	}
	u := url.URL{
		Scheme: scheme,
		Host:   host,
		Path:   JoinPrefix(o.Prefix, mountPrefix),
	}
	return strings.TrimRight(u.String(), "/")
}

// Hostname returns the host without any port or IPv6 brackets.
func (o RequestOrigin) Hostname() string {
	if h, _, err := net.SplitHostPort(o.Host); err == nil {
		return strings.Trim(h, "[]")
	}
	return strings.Trim(o.Host, "[]")
}

// Port returns the explicit port carried on Host, or 0 if none was specified.
func (o RequestOrigin) Port() int {
	_, p, err := net.SplitHostPort(o.Host)
	if err != nil || p == "" {
		return 0
	}
	n, err := strconv.Atoi(p)
	if err != nil || n <= 0 || n > 65535 {
		return 0
	}
	return n
}

// ForwardedProto returns the rightmost proxy's "http" or "https" value.
func ForwardedProto(r *http.Request) string {
	switch strings.ToLower(lastForwardedValue(r, "X-Forwarded-Proto")) {
	case "http":
		return "http"
	case "https":
		return "https"
	default:
		return ""
	}
}

// ForwardedHost returns the sanitized rightmost X-Forwarded-Host entry.
func ForwardedHost(r *http.Request) string {
	return SanitizeHost(lastForwardedValue(r, "X-Forwarded-Host"))
}

// ForwardedPrefix returns the sanitized rightmost X-Forwarded-Prefix entry.
func ForwardedPrefix(r *http.Request) string {
	return SanitizePrefix(lastForwardedValue(r, "X-Forwarded-Prefix"))
}

func lastForwardedValue(r *http.Request, name string) string {
	if r == nil {
		return ""
	}
	values := r.Header.Values(name)
	if len(values) == 0 {
		return ""
	}
	value := values[len(values)-1]
	return strings.TrimSpace(value[strings.LastIndexByte(value, ',')+1:])
}

// SanitizeHost validates and trims an HTTP Host or X-Forwarded-Host value.
func SanitizeHost(host string) string {
	host = strings.TrimSpace(host)
	if host == "" || len(host) > 255 {
		return ""
	}
	name := host
	if h, p, err := net.SplitHostPort(host); err == nil {
		port, err := strconv.ParseUint(p, 10, 16)
		if err != nil || port == 0 {
			return ""
		}
		name = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		name = host[1 : len(host)-1]
	} else if strings.Contains(host, ":") {
		return ""
	}
	if strings.HasPrefix(host, "[") {
		ip, err := netip.ParseAddr(name)
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return ""
		}
		return host
	}
	if name == "" {
		return ""
	}
	for _, c := range name {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '-' && c != '_' {
			return ""
		}
	}
	return host
}

// SanitizePrefix validates a reverse-proxy path prefix such as "/media" or
// "/ether/app", stripping trailing slashes and rejecting open-redirect or
// traversal forms ("//evil.com", "/../x", control characters, queries).
func SanitizePrefix(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 256 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f {
			return ""
		}
		switch c {
		case '\\', '?', '#', '<', '>', '"', '\'', '|':
			return ""
		}
	}
	if strings.Contains(s, "://") || strings.HasPrefix(s, "//") {
		return ""
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	s = strings.TrimRight(s, "/")
	if s == "" {
		return ""
	}
	parts := strings.Split(s[1:], "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return ""
		}
	}
	return s
}

// JoinPrefix combines a reverse-proxy prefix with an Ether mount prefix without
// duplicating mountPrefix when forwardedPrefix already ends with it on a path
// segment boundary.
func JoinPrefix(forwardedPrefix, mountPrefix string) string {
	fp := SanitizePrefix(forwardedPrefix)
	mp := SanitizePrefix(mountPrefix)
	if fp == "" {
		return mp
	}
	if mp == "" {
		return fp
	}
	lf, lm := strings.ToLower(fp), strings.ToLower(mp)
	if strings.HasSuffix(lf, lm) {
		return fp
	}
	return fp + mp
}

// RedirectPath builds a safe relative redirect Location combining any trusted
// X-Forwarded-Prefix, mountPrefix, and targetPath (which should start with "/").
func RedirectPath(forwardedPrefix, mountPrefix, targetPath string) string {
	if !strings.HasPrefix(targetPath, "/") {
		targetPath = "/" + targetPath
	}
	prefix := JoinPrefix(forwardedPrefix, mountPrefix)
	out := prefix + targetPath
	if strings.HasPrefix(out, "//") {
		return "/" + strings.TrimLeft(out, "/")
	}
	return out
}

// ValidOrigin accepts an exact HTTP origin for use in a CSP source list.
func ValidOrigin(raw string) bool {
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") &&
		u.Hostname() != "" && u.User == nil && raw == u.Scheme+"://"+u.Host &&
		!strings.ContainsAny(raw, "'\";*\\ \r\n\t")
}

// ValidClientLaunchParent accepts normal web origins and Vela Desktop's exact
// privileged origin. A custom origin is permitted only as a frame parent,
// never as the HTTP origin used to issue or redeem a ticket.
func ValidClientLaunchParent(raw string) bool {
	return raw == "vela-app://app" || ValidOrigin(raw)
}
