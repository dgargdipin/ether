package config

import (
	"errors"
	"net/url"
	"strings"
)

// StremioBaseURL returns an addon's base URL from its install URL: a stremio://
// link becomes https://, and a trailing /manifest.json or /configure is
// removed. The path keeps the addon's settings segment, if any.
func StremioBaseURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if rest, ok := strings.CutPrefix(raw, "stremio://"); ok {
		raw = "https://" + rest
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("stremio: the addon URL must be an http(s) or stremio:// install link")
	}
	u.RawQuery, u.Fragment, u.User = "", "", nil
	p := strings.TrimRight(u.EscapedPath(), "/")
	for _, suffix := range []string{"/manifest.json", "/configure"} {
		p = strings.TrimSuffix(p, suffix)
	}
	u.RawPath, u.Path = "", ""
	if p != "" {
		if u.Path, err = url.PathUnescape(p); err != nil {
			return nil, errors.New("stremio: the addon URL path is not valid")
		}
		u.RawPath = p
	}
	return u, nil
}
