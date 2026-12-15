package admin

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/admins"
)

func (h *Handler) admitAdministrator(r *http.Request, role admins.Role) bool {
	pattern := r.Pattern
	if _, path, ok := strings.Cut(pattern, " "); ok {
		pattern = path
	}
	if pattern == "/api/plugins/" {
		tail := strings.TrimPrefix(r.URL.Path, pattern)
		id, operation, nested := strings.Cut(tail, "/")
		switch {
		case tail == "" || tail == "catalogue":
			pattern = strings.TrimSuffix(r.URL.Path, "/")
		case nested && id != "" && (operation == "icon" || operation == "disable"):
			pattern = pattern + "{id}/" + operation
		}
	}
	switch pattern {
	case "/api/playback/", "/api/onair/", "/api/cache/":
		pattern = r.URL.Path
	}
	if !mountedAdministratorAllowed(r, pattern) {
		return false
	}
	if pattern == "/api/libraries/" && r.Method == http.MethodPost {
		path := strings.TrimPrefix(r.URL.Path, "/api/libraries/")
		if path == "list" || path == "preview" || path == "collection-sources" {
			pattern = r.URL.Path
		}
	}
	if !role.Allows(r.Method, pattern) {
		return false
	}
	if pattern == "/api/status/{name}" && !administratorStatus(role, r.PathValue("name")) {
		return false
	}
	if !strings.HasPrefix(pattern, "/api/users/{id}") && !strings.HasPrefix(pattern, "/api/viewers/{id}") {
		return true
	}
	// The viewer workspace must never let a delegated role change the server
	// owner or bypass the checks on administrator membership.
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || h.deps.ActiveViewer == nil {
		return false
	}
	viewer, err := h.deps.ActiveViewer(r.Context(), id)
	if err != nil || viewer == nil || viewer.IsOwner {
		return false
	}
	return r.Method == http.MethodGet || r.Method == http.MethodHead || !h.isAdminsMember(r.Context(), id)
}

func administratorStatus(role admins.Role, name string) bool {
	switch name {
	case "sessions":
		return role.Has("activity.view")
	case "cache", "providers", "indexers":
		return role.Has("sources.view")
	case "catalog":
		return role.Has("library.view")
	case "hwaccel":
		return role.Has("server.view")
	default:
		return false
	}
}

// Credential-bearing parts of opaque mounts retain the owner boundary.
func mountedAdministratorAllowed(r *http.Request, pattern string) bool {
	if pattern == "/api/safety/viewers" || pattern == "/api/safety/viewers/" {
		return false
	}
	if pattern == "/api/livetv" || pattern == "/api/livetv/" {
		tail := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/livetv"), "/")
		first, rest, _ := strings.Cut(tail, "/")
		switch first {
		case "groups", "policies", "guide", "plex-guide", "usage":
			return true
		case "channels":
			return rest == "summary" && (r.Method == http.MethodGet || r.Method == http.MethodHead)
		default:
			return false
		}
	}
	if pattern == "/api/libraries" || pattern == "/api/libraries/" {
		path := strings.TrimPrefix(r.URL.Path, "/api/libraries/")
		return !strings.Contains("/"+path+"/", "/setup/") && !strings.Contains("/"+path+"/", "/live/")
	}
	return true
}
