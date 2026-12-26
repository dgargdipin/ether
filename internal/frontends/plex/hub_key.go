package plex

import (
	"net/url"
	"strings"
)

// composeHubKey keeps the destination's query when adding a listing's
// parameters or rewriting the metadata path. Only presentation callers
// explicitly replace an existing value.
func composeHubKey(raw, path string, add url.Values, replace ...string) string {
	if raw == "" && path == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return raw
	}
	if path != "" {
		u.Path, u.RawPath = path, ""
	}
	for param, values := range add {
		if !q.Has(param) {
			q[param] = values
		}
	}
	for _, param := range replace {
		if add.Has(param) {
			q[param] = add[param]
		}
	}
	for _, param := range []string{"contentDirectoryID", "etherHub", shelfGenerationParam} {
		if len(q[param]) > 1 {
			q.Set(param, q.Get(param))
		}
	}
	u.RawQuery = q.Encode()
	u.ForceQuery = false
	return u.String()
}

// Keep the PMS metadata subset for unpaged hubKey reads. The listing
// parameters let the same URL continue through the full-row route.
func pageableHubKey(detail, listing string) string {
	u, err := url.Parse(listing)
	if err != nil {
		return detail
	}
	id, ok := strings.CutPrefix(u.Path, "/hubs/items/")
	if !ok || id == "" {
		return detail
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return detail
	}
	if !q.Has("etherHub") {
		q.Set("etherHub", id)
	}
	return composeHubKey(detail, "", q)
}
