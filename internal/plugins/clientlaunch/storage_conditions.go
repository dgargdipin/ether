package clientlaunch

import (
	"net/http"
	"strings"
)

func slotPrecondition(r *http.Request, tag string, exists bool) int {
	match := strings.Join(r.Header.Values("If-Match"), ",")
	if match != "" && !slotTagMatches(match, tag, exists, false) {
		return http.StatusPreconditionFailed
	}
	noneMatch := strings.Join(r.Header.Values("If-None-Match"), ",")
	if slotTagMatches(noneMatch, tag, exists, true) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			return http.StatusNotModified
		}
		return http.StatusPreconditionFailed
	}
	return 0
}

func slotTagMatches(list, tag string, exists, allowWeak bool) bool {
	if !exists {
		return false
	}
	list = strings.TrimSpace(list)
	if list == "*" {
		return true
	}
	for list != "" {
		if rest, empty := strings.CutPrefix(list, ","); empty {
			list = strings.TrimSpace(rest)
			continue
		}
		value, weak := strings.CutPrefix(list, "W/")
		value, quoted := strings.CutPrefix(value, `"`)
		if !quoted {
			return false
		}
		// The comma separator can also appear inside the quoted tag.
		opaque, rest, closed := strings.Cut(value, `"`)
		rest = strings.TrimSpace(rest)
		if !closed || rest != "" && rest[0] != ',' {
			return false
		}
		if (!weak || allowWeak) && `"`+opaque+`"` == tag {
			return true
		}
		list = rest
	}
	return false
}
