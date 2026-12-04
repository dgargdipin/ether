package config

import (
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// PublicURLEnv names the one public address of this Ether instance, for
// deployments behind a reverse proxy that owns the public name (and, for
// https, the TLS certificate). When set it replaces the saved Plex address
// settings: Ether publishes only this URL to plex.tv, does no WAN/IP
// probing or port mapping, and — for an https URL — requests no
// plex.direct certificate. It is never written to config.json.
const PublicURLEnv = "ETHER_PUBLIC_URL"

// envPublicURL parses ETHER_PUBLIC_URL. set reports a non-blank value;
// normalized is "" when the value is not a valid http(s) server URL.
func envPublicURL() (normalized string, set bool) {
	raw := strings.TrimSpace(os.Getenv(PublicURLEnv))
	if raw == "" {
		return "", false
	}
	if len(raw) > 512 || strings.ContainsAny(raw, " \t\r\n()<>\"'\\|?#") {
		return "", true
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", true
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", true
	}
	if u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", true
	}
	if u.Path != "" && u.Path != "/" {
		return "", true
	}
	host := u.Hostname()
	if host == "" || strings.HasSuffix(u.Host, ":") {
		return "", true
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() != nil && strings.ContainsAny(u.Host, "[]") {
			return "", true
		}
	} else if strings.ContainsAny(u.Host, "[]") || !validPublicDNSName(host) {
		return "", true
	}
	host = strings.ToLower(host)
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 || n > 65535 {
			return "", true
		}
		u.Host = net.JoinHostPort(host, p)
	} else if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
		u.Host = "[" + host + "]"
	} else {
		u.Host = host
	}
	u.Path, u.RawPath = "", ""
	return u.String(), true
}

func validPublicDNSName(host string) bool {
	if host == "" || len(host) > 253 || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}

// EnvPublicURL returns the normalized ETHER_PUBLIC_URL, or "" when it is
// unset or invalid.
func EnvPublicURL() string {
	normalized, _ := envPublicURL()
	return normalized
}

// EnvPublicURLSet reports whether ETHER_PUBLIC_URL is set to a non-blank
// value, valid or not. A set-but-invalid value still locks the saved Plex
// address settings and publishes nothing, rather than falling back to
// publishing LAN/WAN addresses the operator meant to suppress.
func EnvPublicURLSet() bool {
	_, set := envPublicURL()
	return set
}

// EnvPublicURLHost is the host name (no port) of the normalized
// ETHER_PUBLIC_URL, or "".
func EnvPublicURLHost() string {
	raw := EnvPublicURL()
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// EffectiveCustomURLs is the custom-URL list Ether publishes and links
// with: only ETHER_PUBLIC_URL when set, else the saved list. A copy.
func (p Plex) EffectiveCustomURLs() []string {
	if normalized, set := envPublicURL(); set {
		if normalized == "" {
			return nil
		}
		return []string{normalized}
	}
	return append([]string(nil), p.CustomURLs...)
}

// EffectiveRemoteAccess reports whether Ether publishes its detected
// public address. With ETHER_PUBLIC_URL set the proxy address is the only
// published route, which is the existing remote-access-off path.
func (p Plex) EffectiveRemoteAccess() bool {
	if EnvPublicURLSet() {
		return false
	}
	return p.RemoteAccess
}

// EffectiveUseUPnP reports whether Ether asks the router for a port
// mapping. Never with ETHER_PUBLIC_URL set.
func (p Plex) EffectiveUseUPnP() bool {
	if EnvPublicURLSet() {
		return false
	}
	return p.UseUPnP
}

// EffectivePublicHost is the public host name Ether reports: the
// ETHER_PUBLIC_URL host when set, else the saved public host.
func (p Plex) EffectivePublicHost() string {
	if EnvPublicURLSet() {
		return EnvPublicURLHost()
	}
	return p.PublicHost
}

// EffectivePublicPort is the public port Ether reports: the
// ETHER_PUBLIC_URL port (its scheme default when none is written) when
// set and valid, else the saved public port.
func (p Plex) EffectivePublicPort() int {
	if normalized, set := envPublicURL(); set {
		if normalized == "" {
			return p.PublicPort
		}
		u, err := url.Parse(normalized)
		if err != nil {
			return p.PublicPort
		}
		if port := u.Port(); port != "" {
			if n, err := strconv.Atoi(port); err == nil {
				return n
			}
		}
		if u.Scheme == "https" {
			return 443
		}
		return 80
	}
	return p.PublicPort
}

// SkipPlexDirectCert reports whether plex.direct certificate requests are
// pointless: an https ETHER_PUBLIC_URL means the proxy in front provides
// TLS for the only published address.
func (p Plex) SkipPlexDirectCert() bool {
	return strings.HasPrefix(EnvPublicURL(), "https://")
}
