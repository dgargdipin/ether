package plugins

import (
	"net/http"
	"net/url"
	"strings"
)

// FrontendRedirectLocation returns the Location a frontend adapter can relay.
// The host's minted media tickets are root-relative. Keep redirects on this
// origin and reject credentials and browser URL normalization tricks.
func FrontendRedirectLocation(resp Response) string {
	switch resp.Status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
	default:
		return ""
	}
	var v string
	var found bool
	for key, value := range resp.Headers {
		if !strings.EqualFold(key, "Location") {
			continue
		}
		if found && v != value {
			return ""
		}
		v, found = value, true
	}
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" || !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return ""
	}
	decoded, err := url.PathUnescape(v)
	if err != nil {
		return ""
	}
	for _, c := range decoded {
		if c <= 32 || c == 127 || c == '\\' {
			return ""
		}
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return ""
	}
	for key := range q {
		switch strings.ToLower(key) {
		case "token", "x-plex-token", "access_token", "refresh_token", "api_key", "apikey", "password", "authorization", "x-auth-token":
			return ""
		}
	}
	return v
}
