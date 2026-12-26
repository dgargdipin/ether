package core

import (
	"net/url"
	"strings"
)

// PluginQuerySecretKey names a host-only, origin-bound outbound credential.
const PluginQuerySecretKey = "_ether_query_secret"

// HasPluginQuerySecret detects a credential reference even if strict query
// parsing would reject its value or a neighboring parameter.
func HasPluginQuerySecret(raw string) bool {
	raw, _, _ = strings.Cut(raw, "#")
	_, query, _ := strings.Cut(raw, "?")
	for field := range strings.FieldsFuncSeq(query, func(r rune) bool { return r == '&' || r == ';' }) {
		key, _, _ := strings.Cut(field, "=")
		if decoded, err := url.QueryUnescape(key); err == nil && decoded == PluginQuerySecretKey {
			return true
		}
	}
	return false
}
