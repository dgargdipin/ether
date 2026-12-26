package plugins

import (
	"context"
	"os"
	"slices"
	"strings"
)

// The library search switch controls participation in global title search.
// It is an owner setting, so it is not a manifest capability.
const roleLibrarySearch Capability = "library_search"

func (r *Record) applyRoleEnvironment() {
	if raw, ok := os.LookupEnv(pluginEnvName(r.ID, "ROLES_OFF")); ok {
		var off []Capability
		for _, name := range strings.Split(raw, ",") {
			role := Capability(strings.TrimSpace(name))
			if slices.Contains(r.Manifest.AddonRoles(), role) && !slices.Contains(off, role) {
				off = append(off, role)
			}
		}
		r.RolesOff, r.Manifest.rolesOff = off, off
		r.rolesRevision = raw
		r.rolesManaged = true
	}
	if raw, ok := os.LookupEnv(pluginEnvName(r.ID, "SOURCE_SCOPE")); ok {
		scope := strings.TrimSpace(raw)
		if scope == "shared" || (scope == "own" && r.Manifest.AllowsOwnSource()) {
			r.Manifest.sourceScope = scope
			r.scopeManaged = true
		}
	}
}

// PluginRoleSettings describes the installed plugin's available owner controls.
type PluginRoleSettings struct {
	Roles        []RoleState `json:"roles"`
	RolesManaged bool        `json:"rolesManaged,omitempty"`
	SourceScope  string      `json:"sourceScope,omitempty"`
	ScopeManaged bool        `json:"scopeManaged,omitempty"`
}

func (r Record) RoleSettings() PluginRoleSettings {
	state := PluginRoleSettings{Roles: []RoleState{}, RolesManaged: r.rolesManaged, ScopeManaged: r.scopeManaged}
	for _, role := range r.Manifest.AddonRoles() {
		state.Roles = append(state.Roles, RoleState{Role: role, On: !slices.Contains(r.RolesOff, role)})
	}
	if r.Manifest.AllowsOwnSource() && slices.Contains(r.Manifest.AddonRoles(), CapStreamSource) {
		state.SourceScope = r.Manifest.SourceScope()
	}
	return state
}

// SetSourceScope saves an override. Empty restores the manifest's default.
func (m *Manager) SetSourceScope(ctx context.Context, id, scope string) (Record, error) {
	r, err := m.store.record(ctx, id)
	if err != nil {
		return Record{}, err
	}
	if r.scopeManaged {
		return Record{}, &ValidationError{[]FieldError{{"sourceScope", "Source scope is set by the server environment."}}}
	}
	if r.RoleSettings().SourceScope == "" || (scope != "" && scope != "own" && scope != "shared") {
		return Record{}, &ValidationError{[]FieldError{{"sourceScope", "Choose where this plugin can look for copies."}}}
	}
	res, err := m.store.db.ExecContext(ctx, `UPDATE plugins_installed SET source_scope=?, updated_at=? WHERE id=?`, scope, m.now().Unix(), id)
	if err != nil {
		return Record{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Record{}, ErrNotFound
	}
	m.store.hostAccessChanged(ctx)
	m.broadcast(ctx, id)
	return m.Get(ctx, id)
}

// Reject stale callbacks after a role is switched off. Match the dedicated
// routes only: some routes (notably Stremio streams and catalogues) are also
// used by other roles, whose adapters select the appropriate contribution.
func (m Manifest) roleAllowsCall(path string) bool {
	if len(m.rolesOff) == 0 {
		return true
	}
	path, _, _ = strings.Cut(path, "?")
	var role Capability
	switch {
	case isSourceCallerBoundRoute(path), path == "/ether/source/file-coverage":
		role = CapStreamSource
	case strings.HasPrefix(path, "/ether/tool/"):
		role = CapTools
	case strings.HasPrefix(path, "/ether/v1/frontend/"):
		role = CapFrontendAdapter
	case strings.HasPrefix(path, "/ether/v1/screens/"):
		role = CapScreens
	case strings.HasPrefix(path, "/ether/v1/live/"):
		role = CapLiveEvents
	case path == "/ether/event":
		role = CapEvents
	case strings.HasPrefix(path, "/ether/markers/"):
		role = CapMarkers
	case strings.HasPrefix(path, "/ether/metadata/"):
		role = CapMetadata
	case strings.HasPrefix(path, "/ether/subtitles/"), strings.HasPrefix(path, "/subtitles/"):
		role = CapSubtitles
	case path == "/ether/channels.json", strings.HasPrefix(path, "/ether/guide/"):
		role = CapLiveTV
	case strings.HasPrefix(path, "/ether/action/"):
		// Setup and flow actions also use this route.
		return true
	case strings.HasPrefix(path, "/ether/v1/kinds/"):
		switch {
		case strings.HasSuffix(path, "/resolve") && !strings.HasSuffix(path, "/live/resolve"):
			role = CapKindResolver
		case strings.HasSuffix(path, "/match"):
			role = CapMatcher
		case strings.HasSuffix(path, "/browse"), strings.HasSuffix(path, "/changes"),
			strings.HasSuffix(path, "/expand"), strings.HasSuffix(path, "/search"),
			strings.HasSuffix(path, "/identify"), strings.HasSuffix(path, "/import"),
			strings.HasSuffix(path, "/related"), strings.HasSuffix(path, "/lyrics"):
			role = CapCatalogProvider
		}
	}
	return !slices.Contains(m.rolesOff, role)
}
