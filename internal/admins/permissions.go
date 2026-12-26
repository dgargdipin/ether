package admins

import (
	"net/http"
	"slices"
	"strings"
)

// Group is one block of the permission editor. View lets a member open the
// area; Manage lets them change it.
type Group struct {
	Key         string   `json:"key"`
	Permissions []string `json:"permissions"`
	// Segments are the /api/<segment> areas the group covers.
	Segments []string `json:"-"`
	// Console routes the group opens, for the sidebar.
	Routes []string `json:"routes"`
}

// Catalog is every permission, grouped as the console shows them. Areas not
// listed here are open only to the owner and administrators with full access.
var Catalog = []Group{
	{Key: "activity", Permissions: []string{"activity.view", "activity.control"},
		Segments: []string{"activity", "stats", "experience", "quality", "insights", "timeline", "devices"},
		Routes:   []string{"/activity"}},
	{Key: "viewers", Permissions: []string{"viewers.view", "viewers.manage"},
		Segments: []string{"viewers", "users", "invite", "quickconnect", "safety", "viewer-plex-defaults", "access", "groups", "newsletter"},
		Routes:   []string{"/viewers"}},
	{Key: "library", Permissions: []string{"library.view", "library.manage"},
		Segments: []string{"libraries", "local-folders", "library", "catalog", "metadata", "admin", "collections", "pages", "posters", "poster-folders", "row-sources",
			"discovery", "recommendations", "calendar", "onair", "markers", "availability", "views", "provider-import", "image",
			"subtitle-sync", "adoption", "overlays"},
		Routes: []string{"/libraries", "/collections", "/metadata", "/recommendations", "/calendar"}},
	{Key: "sources", Permissions: []string{"sources.view", "sources.manage"},
		Segments: []string{"sources", "releases", "indexer", "indexer-order", "indexer-sites", "indexer-usage", "cache", "debrid",
			"stream-preferences", "mdblist", "simkl", "arr-integrations", "pins", "blocklist", "quality-import"},
		Routes: []string{"/sources", "/releases", "/cache"}},
	{Key: "livetv", Permissions: []string{"livetv.view", "livetv.manage"},
		Segments: []string{"livetv", "guide", "channels", "programme"},
		Routes:   []string{"/livetv"}},
	{Key: "apps", Permissions: []string{"apps.view", "apps.manage"},
		Segments: []string{"frontends", "apps", "vela", "media-servers", "plex", "services", "remote-access", "playback"},
		Routes:   []string{"/apps", "/services", "/playback"}},
	{Key: "plugins", Permissions: []string{"plugins.view", "plugins.manage"},
		Segments: []string{"plugins", "plugins-setup", "plugin-tests", "extend", "flows", "agent", "mcp", "llm", "proposals", "actions"},
		Routes:   []string{"/plugins", "/flows"}},
	{Key: "server", Permissions: []string{"server.view", "server.manage"},
		Segments: []string{"config", "server", "notifications", "outbound", "maintenance", "updates", "backups", "restore", "cluster",
			"system", "hardware", "migration", "test", "disk", "health", "problems"},
		Routes: []string{"/server", "/notifications", "/maintenance", "/problems", "/cluster"}},
	{Key: "logs", Permissions: []string{"logs.view"},
		Segments: []string{"logs", "audit-log", "support", "traces"},
		Routes:   []string{"/problems/logs", "/problems/audit-log"}},
	{Key: "admins", Permissions: []string{"admins.manage"},
		Segments: []string{"admins"},
		Routes:   []string{"/viewers/admins"}},
}

const (
	OwnerOnly   = "owner"
	ConsoleRead = "console"
)

// These areas can expose credentials or change how the server authenticates,
// executes code, or stores data.
var ownerAreas = strings.Fields("auth me setup identities password owner config test outbound maintenance updates backups restore cluster database migration adoption plugins-setup plugin-tests flows agent mcp llm proposals actions arr-integrations debrid mdblist simkl support traces notifications web-player auth-lockouts owner-api owner-api-tokens console-credentials addon-relay invite access indexer-sites sources credentials plex-auth owner-tokens plex-servers viewer-groups profile-photo")

var readPosts = map[string]bool{
	"/api/collections/list":                          true,
	"/api/collections/preview":                       true,
	"/api/collections/template-bundles/{id}/preview": true,
	"/api/collections/addon-imports/preview":         true,
	"/api/catalog/visibility/preview":                true,
	"/api/catalog/search":                            true,
	"/api/catalog/browse":                            true,
	"/api/libraries/list":                            true,
	"/api/libraries/preview":                         true,
	"/api/libraries/collection-sources":              true,
	"/api/catalog/facets":                            true,
}

var known = func() map[string]bool {
	m := map[string]bool{}
	for _, g := range Catalog {
		for _, p := range g.Permissions {
			m[p] = true
		}
	}
	return m
}()

// changeForView maps each View permission to its stronger permission.
var changeForView = func() map[string]string {
	m := map[string]string{}
	for _, group := range Catalog {
		if len(group.Permissions) == 2 {
			m[group.Permissions[0]] = group.Permissions[1]
		}
	}
	return m
}()

// Known reports whether p is a permission.
func Known(p string) bool { return known[p] }

// Has reports whether r holds permission p.
func (r Role) Has(p string) bool {
	if r.FullAccess {
		return true
	}
	if slices.Contains(r.Permissions, p) {
		return true
	}
	change, ok := changeForView[p]
	return ok && slices.Contains(r.Permissions, change)
}

// Permission classifies a registered route. An empty result is denied and
// requires review before it can be delegated.
func Permission(method, pattern string) string {
	rest, ok := strings.CutPrefix(pattern, "/api/")
	if !ok {
		return ""
	}
	area, tail, _ := strings.Cut(strings.TrimSuffix(rest, "/"), "/")
	read := method == http.MethodGet || method == http.MethodHead
	if slices.Contains(ownerAreas, area) || area == "" {
		return OwnerOnly
	}
	switch area {
	case "openapi.json":
		return OwnerOnly
	case "artwork":
		if tail == "mediux" || strings.HasPrefix(tail, "mediux/") {
			return OwnerOnly
		}
	case "playback":
		if tail == "prowlarr" || strings.HasPrefix(tail, "prowlarr/") {
			return OwnerOnly
		}
	case "onair":
		if tail == "downloader/install" || tail == "assets/import" ||
			strings.HasPrefix(tail, "reels/") && strings.HasSuffix(tail, "/clips/import") {
			return OwnerOnly
		}
	case "cache":
		if tail == "vault/import" || strings.HasPrefix(tail, "vault/import/") || tail == "vault/fetches" {
			return OwnerOnly
		}
	case "image":
		if method == http.MethodPost && tail == "remote" {
			return ConsoleRead
		}
	case "collections":
		// Saving a personal favorite requires access to the list.
		if method == http.MethodPut && tail == "{id}/favorite" {
			return "library.view"
		}
	case "admin":
		if tail == "prerolls" || strings.HasPrefix(tail, "prerolls/") {
			return OwnerOnly
		}
	case "extend":
		if read && (tail == "registry" || tail == "registry/{path...}") {
			return ConsoleRead
		}
		return OwnerOnly
	case "status":
		if read && tail == "" {
			return "activity.view"
		}
		if read && tail == "{name}" {
			return ConsoleRead
		}
		return OwnerOnly
	case "bootstrap", "health", "ready", "startup-status", "dashboard", "season":
		if read && tail == "" {
			return ConsoleRead
		}
		return OwnerOnly
	case "stream":
		// The unfiltered stream includes updates for every console area.
		return OwnerOnly
	case "plugins":
		if read && (pattern == "/api/plugins" || tail == "catalogue" || tail == "{id}/icon") {
			return "plugins.view"
		}
		if method == http.MethodPost && tail == "{id}/disable" {
			return "plugins.manage"
		}
		return OwnerOnly
	case "plex":
		if read && tail == "status" {
			return "apps.view"
		}
		return OwnerOnly
	case "frontends":
		if tail == "qr" || strings.Contains(tail, "settings") || strings.Contains(tail, "api-keys") || strings.HasPrefix(tail, "dlna/") {
			return OwnerOnly
		}
	case "server":
		if tail == "restart" || tail == "proxy-hint" {
			return OwnerOnly
		}
	case "logs":
		if tail == "stream" {
			return OwnerOnly
		}
		if !read {
			return "server.manage"
		}
	case "viewers", "users", "vela":
		for _, part := range strings.Split(tail, "/") {
			switch part {
			case "apps", "settings", "api-keys", "password", "profile-pin", "profile", "history", "invite", "identities",
				"xtream", "dlna", "local", "trakt", "plex-watch", "merge", "import-plex", "match-plex", "skins", "sign-in-providers", "directory-account", "contact-info":
				return OwnerOnly
			}
		}
	}
	group, ok := groupFor(area)
	if !ok {
		return ""
	}
	if read || method == http.MethodPost && readPosts[pattern] {
		return group.Permissions[0]
	}
	if len(group.Permissions) == 1 && group.Key != "admins" {
		return OwnerOnly
	}
	return group.Permissions[len(group.Permissions)-1]
}

// Allows checks a role against the matched route. The owner boundary takes
// precedence over a Full access role.
func (r Role) Allows(method, pattern string) bool {
	p := Permission(method, pattern)
	if p == ConsoleRead {
		return true
	}
	if p == "" || p == OwnerOnly {
		return false
	}
	return r.Has(p)
}

func groupFor(segment string) (Group, bool) {
	for _, g := range Catalog {
		for _, s := range g.Segments {
			if s == segment {
				return g, true
			}
		}
	}
	return Group{}, false
}

// CanGrant reports whether a member holding by may hand out role r: never a
// full-access role, and only permissions they hold themselves. The owner may
// grant anything; pass ownerAll for them.
func CanGrant(by Role, ownerAll bool, r Role) bool {
	if ownerAll {
		return true
	}
	if r.FullAccess {
		return false
	}
	if by.FullAccess {
		return true
	}
	for _, p := range r.Permissions {
		if !by.Has(p) {
			return false
		}
	}
	return true
}
