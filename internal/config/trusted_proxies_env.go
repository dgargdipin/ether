package config

import (
	"os"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
)

// TrustedProxiesEnv supplies the trusted reverse-proxy list for this process,
// so container and Kubernetes deployments behind a proxy (Traefik, Caddy,
// Nginx) can declare it without the console. Entries are IP addresses, CIDR
// ranges or host names, separated by commas or whitespace. When set it
// replaces Server.TrustedProxyCIDRs and is never written to config.json.
const TrustedProxiesEnv = "ETHER_TRUSTED_PROXIES"

// EnvTrustedProxies returns the valid environment entries and the 1-based
// positions of invalid entries. A nil list means the override is blank or unset.
func EnvTrustedProxies() (entries []string, invalid []int) {
	raw := strings.TrimSpace(os.Getenv(TrustedProxiesEnv))
	if raw == "" {
		return nil, nil
	}
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	entries = make([]string, 0, len(fields))
	for i, entry := range fields {
		if strings.Contains(entry, "://") || clientnet.ValidateProxyEntry(entry) != nil {
			invalid = append(invalid, i+1)
			continue
		}
		entries = append(entries, entry)
	}
	return entries, invalid
}

// EffectiveTrustedProxyCIDRs is the trusted-proxy list Ether applies: the
// ETHER_TRUSTED_PROXIES entries when set, else the saved list. The result is
// a copy.
func (s Server) EffectiveTrustedProxyCIDRs() []string {
	if env, _ := EnvTrustedProxies(); env != nil {
		return env
	}
	return append([]string(nil), s.TrustedProxyCIDRs...)
}
