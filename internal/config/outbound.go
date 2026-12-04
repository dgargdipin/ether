package config

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Outbound is this computer's optional proxy for source traffic.
// It is node-local and off by default. While it is off, Ether dials the
// way it always has. Passwords are sealed with the other secrets; the URL
// must not carry them.
type Outbound struct {
	Enabled bool `json:"enabled"`
	// Preset is "gluetun", "custom", or empty. It only affects the owner
	// console; routing uses URL.
	Preset   string `json:"preset,omitempty"`
	URL      string `json:"url"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	// Source routes default on. Metadata and Plex account services stay off
	// until the owner opts in. Updates, UPnP and remote access are never routed.
	Indexers bool `json:"indexers"`
	Stremio  bool `json:"stremio"`
	// LiveTV is IPTV playlists, guides and channel streams (including
	// Xtream movies and series), separate from add-ons so an owner can send
	// only Live TV through the proxy.
	LiveTV   bool `json:"liveTV"`
	Debrid   bool `json:"debrid"`
	Usenet   bool `json:"usenet"`
	Metadata bool `json:"metadata"`
	// PlexTV is account and server-control traffic to plex.tv: sign-in,
	// claim, publishing, resources, sharing, presence and certificates. It
	// never includes requests served by Ether's Plex frontend or media streams.
	PlexTV bool `json:"plextv"`
	// Extras is trailers, extras and theme music (yt-dlp, ffmpeg and
	// trailer fetches). Off by default, like Metadata.
	Extras bool `json:"extras"`
	// Bypass are extra hostnames that stay on the normal route.
	// Loopback and literal private addresses always do.
	Bypass      []string       `json:"bypass,omitempty"`
	Rules       []OutboundRule `json:"rules,omitempty"`
	lockedRules []string
}

const (
	OutboundProxyEnv       = "ETHER_OUTBOUND_PROXY"
	OutboundProxyFileEnv   = "ETHER_OUTBOUND_PROXY_FILE"
	OutboundProxyRoutesEnv = "ETHER_OUTBOUND_PROXY_ROUTES"
)

var outboundRouteFields = map[string]string{
	"indexers": "indexers", "stremio": "stremio", "livetv": "liveTV",
	"debrid": "debrid", "usenet": "usenet", "metadata": "metadata",
	"extras": "extras", "plextv": "plextv",
}

// EnvOutboundLocks returns operator-owned outbound settings as config paths
// and values. The proxy address may contain credentials here; they are split
// before the effective config reaches the API. A routes value owns the whole
// route set, so an omitted route is explicitly direct.
func EnvOutboundLocks() (map[string]any, error) {
	raw := strings.TrimSpace(os.Getenv(OutboundProxyEnv))
	file := strings.TrimSpace(os.Getenv(OutboundProxyFileEnv))
	source := OutboundProxyEnv
	if raw == "" && file != "" {
		source = OutboundProxyFileEnv
		f, err := os.Open(file)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", OutboundProxyFileEnv, err)
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, maxEnvSecretFileBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", OutboundProxyFileEnv, err)
		}
		if len(b) > maxEnvSecretFileBytes {
			return nil, fmt.Errorf("%s exceeds %d bytes", OutboundProxyFileEnv, maxEnvSecretFileBytes)
		}
		raw = strings.TrimSpace(string(b))
		if raw == "" {
			return nil, fmt.Errorf("%s is empty", OutboundProxyFileEnv)
		}
	}
	var locks map[string]any
	if raw != "" {
		u, err := parseEnvProxyURL(raw)
		if err != nil {
			return nil, fmt.Errorf("%s is not a valid outbound proxy address", source)
		}
		username, password := "", ""
		if u.User != nil {
			username = u.User.Username()
			password, _ = u.User.Password()
			u.User = nil
		}
		locks = map[string]any{
			"outbound.enabled": true, "outbound.preset": "custom", "outbound.url": u.String(),
			"outbound.username": username, "outbound.password": password,
		}
	}
	if routes, set := os.LookupEnv(OutboundProxyRoutesEnv); set && strings.TrimSpace(routes) != "" {
		selected := map[string]bool{}
		for _, route := range strings.Split(routes, ",") {
			route = strings.ToLower(strings.TrimSpace(route))
			if route == "" {
				continue
			}
			if _, ok := outboundRouteFields[route]; !ok {
				valid := stringMapKeys(outboundRouteFields)
				sort.Strings(valid)
				return nil, fmt.Errorf("%s contains unknown route %q (valid: %s)", OutboundProxyRoutesEnv, route, strings.Join(valid, ", "))
			}
			selected[route] = true
		}
		if locks == nil {
			locks = map[string]any{}
		}
		for route, field := range outboundRouteFields {
			locks["outbound."+field] = selected[route]
		}
	}
	rules, err := outboundEnvRules()
	if err != nil {
		return nil, err
	}
	for _, rule := range rules {
		if locks == nil {
			locks = map[string]any{}
		}
		locks[OutboundRuleLockPrefix+rule.Host] = rule.Proxy
	}
	return locks, nil
}

func outboundEnvSource(path string) string {
	if strings.HasPrefix(path, OutboundRuleLockPrefix) {
		if strings.TrimSpace(os.Getenv(OutboundProxyRulesEnv)) != "" {
			return OutboundProxyRulesEnv
		}
		return OutboundProxyRulesFileEnv
	}
	switch path {
	case "outbound.enabled", "outbound.preset", "outbound.url", "outbound.username", "outbound.password":
		if strings.TrimSpace(os.Getenv(OutboundProxyEnv)) != "" {
			return OutboundProxyEnv
		}
		return OutboundProxyFileEnv
	default:
		return OutboundProxyRoutesEnv
	}
}

func stringMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}

func parseEnvProxyURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || (u.Path != "" && u.Path != "/") {
		return nil, errOutboundURL
	}
	switch u.Scheme {
	case "http", "https", "socks5":
	default:
		return nil, errOutboundURL
	}
	port := u.Port()
	n, nerr := strconv.Atoi(port)
	if port == "" || nerr != nil || n < 1 || n > 65535 {
		return nil, errOutboundURL
	}
	u.Path = ""
	return u, nil
}

// OutboundProblem is one owner-fixable problem with an outbound proxy.
type OutboundProblem struct {
	Field   string
	Message string
}

var errOutboundURL = errors.New("outbound proxy address is not valid")

// Problems reports validation errors. A disabled proxy may keep a blank
// address. A non-empty address is checked either way, and an enabled proxy
// requires one. Messages never include the address or the password.
func (o Outbound) Problems() []OutboundProblem {
	var out []OutboundProblem
	raw := strings.TrimSpace(o.URL)
	switch o.Preset {
	case "", "gluetun", "custom":
	default:
		out = append(out, OutboundProblem{Field: "outbound.preset", Message: "must be a VPN container or a custom address"})
	}
	if strings.TrimSpace(o.Username) != "" && !plainSecret(o.Username, false) {
		out = append(out, OutboundProblem{Field: "outbound.username", Message: "cannot contain spaces or control characters"})
	}
	if o.Password != "" && !plainSecret(o.Password, true) {
		out = append(out, OutboundProblem{Field: "outbound.password", Message: "cannot contain control characters"})
	}
	if raw == "" {
		if o.Enabled {
			out = append(out, OutboundProblem{Field: "outbound.url", Message: "is required when the proxy is on"})
		}
	} else if _, err := parseProxyURL(raw); err != nil {
		out = append(out, OutboundProblem{Field: "outbound.url", Message: "must be an http://, https://, or socks5:// address with a host and port"})
	}
	if len(o.Bypass) > 32 {
		out = append(out, OutboundProblem{Field: "outbound.bypass", Message: "can list at most 32 names"})
	}
	for _, b := range o.Bypass {
		b = strings.TrimSpace(b)
		if b == "" {
			continue
		}
		if !validBypass(b) {
			out = append(out, OutboundProblem{Field: "outbound.bypass", Message: "each entry is a hostname or IP address"})
			break
		}
	}
	return append(out, outboundRuleProblems(o.Rules)...)
}

// ProxyURL is the proxy Ether dials, with username and password attached
// when they are set. The error is fixed text and never contains the URL.
func (o Outbound) ProxyURL() (*url.URL, error) {
	return parseProxyURL(strings.TrimSpace(o.URL))
}

func parseProxyURL(raw string) (*url.URL, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return nil, errOutboundURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, errOutboundURL
	}
	if u.Path != "" && u.Path != "/" {
		return nil, errOutboundURL
	}
	switch u.Scheme {
	case "http", "https", "socks5":
	default:
		return nil, errOutboundURL
	}
	port := u.Port()
	n, nerr := strconv.Atoi(port)
	if port == "" || nerr != nil || n < 1 || n > 65535 {
		return nil, errOutboundURL
	}
	u.Path = ""
	return u, nil
}

func plainSecret(s string, allowSpace bool) bool {
	if len(s) > 256 {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
		if !allowSpace && unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func validBypass(s string) bool {
	if len(s) > 253 || strings.Contains(s, "://") || strings.ContainsAny(s, " /?#@") {
		return false
	}
	host := s
	if h, _, err := net.SplitHostPort(s); err == nil {
		host = h
	}
	host = strings.TrimPrefix(host, ".")
	if host == "" || strings.Contains(host, "..") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return true
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	return true
}
