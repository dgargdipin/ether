package admin

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// adminsSurface is the grant surface for administrator sign-ins. It is not
// the owner surface, so an administrator grant never resolves as the owner.
const adminsSurface = admins.Surface

type adminsMember struct {
	id   int64
	name string
	role admins.Role
}

// adminsAccess resolves an administrator console token to its member and role.
func (h *Handler) adminsAccess(r *http.Request, token string) (adminsMember, bool) {
	if h.deps.Admins == nil || h.deps.IdentityGrants == nil || token == "" {
		return adminsMember{}, false
	}
	ctx := frontend.WithQuietIdentity(r.Context())
	viewer, err := h.deps.IdentityGrants.Resolve(ctx, adminsSurface, token)
	if err != nil || viewer == nil || viewer.IsOwner {
		return adminsMember{}, false
	}
	role, err := h.deps.Admins.RoleOf(r.Context(), viewer.ID)
	if err != nil {
		return adminsMember{}, false
	}
	// Recheck the grant after reading the role, so an in-flight role change
	// cannot give a revoked token the new role.
	if _, err := h.deps.IdentityGrants.Resolve(ctx, adminsSurface, token); err != nil {
		return adminsMember{}, false
	}
	name := strings.TrimSpace(viewer.Title)
	if name == "" {
		name = viewer.Username
	}
	return adminsMember{id: viewer.ID, name: name, role: role}, true
}

func (h *Handler) isAdminsMember(ctx context.Context, viewerID int64) bool {
	if h.deps.Admins == nil {
		return false
	}
	_, err := h.deps.Admins.RoleOf(ctx, viewerID)
	return err == nil
}

// adminsManager reports who is managing admins: the owner, or a member whose
// role holds admins.manage (the route gate already checked that).
func adminsManager(r *http.Request) (access Access, owner bool) {
	access, _ = RequestAccess(r.Context())
	return access, access.Owner
}

type adminsMemberView struct {
	UserID  int64  `json:"userId"`
	RoleID  int64  `json:"roleId"`
	Name    string `json:"name"`
	AddedAt string `json:"addedAt"`
}

// handleAdmins serves the roles, the members and the permission catalogue.
func (h *Handler) handleAdmins(w http.ResponseWriter, r *http.Request) {
	if h.deps.Admins == nil {
		writeError(w, http.StatusNotFound, "not_found", "Administrator roles are unavailable.")
		return
	}
	roles, err := h.deps.Admins.Roles(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "admins_unavailable", "Administrator roles couldn't be read.")
		return
	}
	members, err := h.deps.Admins.Members(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "admins_unavailable", "Administrator roles couldn't be read.")
		return
	}
	views := make([]adminsMemberView, 0, len(members))
	for _, m := range members {
		views = append(views, adminsMemberView{UserID: m.UserID, RoleID: m.RoleID, Name: h.viewerName(r.Context(), m.UserID), AddedAt: m.AddedAt.Format("2006-01-02T15:04:05Z07:00")})
	}
	access, owner := adminsManager(r)
	self := map[string]any{"owner": owner}
	if access.Admins {
		self["userId"] = access.AdministratorID
		self["role"] = access.AdminsRole
	}
	type assignableViewer struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	directory, err := h.storedViewers(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Viewers are unavailable.")
		return
	}
	viewers := make([]assignableViewer, 0, len(directory))
	for _, viewer := range directory {
		if viewer.Active && !viewer.IsOwner {
			name := strings.TrimSpace(viewer.Title)
			if name == "" {
				name = viewer.Username
			}
			viewers = append(viewers, assignableViewer{ID: viewer.ID, Name: name})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"roles": roles, "members": views, "viewers": viewers, "catalog": admins.Catalog, "self": self})
}

func (h *Handler) viewerName(ctx context.Context, id int64) string {
	if h.deps.ActiveViewer == nil {
		return ""
	}
	u, err := h.deps.ActiveViewer(ctx, id)
	if err != nil || u == nil {
		return ""
	}
	if t := strings.TrimSpace(u.Title); t != "" {
		return t
	}
	return u.Username
}

func (h *Handler) handleAdminsRoleSave(w http.ResponseWriter, r *http.Request) {
	r, unlock, ok := h.lockAdminChange(w, r)
	if !ok {
		return
	}
	defer unlock()

	var body admins.Role
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	body.ID = 0
	access, owner := adminsManager(r)
	if raw := r.PathValue("id"); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			writeError(w, http.StatusBadRequest, "invalid", "invalid role")
			return
		}
		current, err := h.deps.Admins.Role(r.Context(), id)
		if err != nil {
			writeAdminsError(w, err)
			return
		}
		// Editing a role is granting it again: the old and the new set must
		// both be within what the manager may hand out, and nobody edits
		// their own role.
		if !admins.CanGrant(access.AdminsRole, owner, current) || (access.Admins && access.AdminsRole.ID == id) {
			writeAdminsError(w, admins.ErrNotAllowed)
			return
		}
		body.ID = id
	}
	if !admins.CanGrant(access.AdminsRole, owner, body) {
		writeAdminsError(w, admins.ErrNotAllowed)
		return
	}
	role, err := h.deps.Admins.SaveRole(r.Context(), body)
	if err != nil {
		writeAdminsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, role)
}

func (h *Handler) handleAdminsRoleDelete(w http.ResponseWriter, r *http.Request) {
	r, unlock, ok := h.lockAdminChange(w, r)
	if !ok {
		return
	}
	defer unlock()

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid", "invalid role")
		return
	}
	access, owner := adminsManager(r)
	current, err := h.deps.Admins.Role(r.Context(), id)
	if err != nil {
		writeAdminsError(w, err)
		return
	}
	if !admins.CanGrant(access.AdminsRole, owner, current) || (access.Admins && access.AdminsRole.ID == id) {
		writeAdminsError(w, admins.ErrNotAllowed)
		return
	}
	if err := h.deps.Admins.DeleteRole(r.Context(), id); err != nil {
		writeAdminsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleAdminsMemberSet(w http.ResponseWriter, r *http.Request) {
	r, unlock, ok := h.lockAdminChange(w, r)
	if !ok {
		return
	}
	defer unlock()

	userID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || userID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid", "invalid viewer")
		return
	}
	var body struct {
		RoleID int64 `json:"roleId"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	access, owner := adminsManager(r)
	if access.Admins && access.AdministratorID == userID {
		writeAdminsError(w, admins.ErrNotAllowed)
		return
	}
	if h.deps.ActiveViewer == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Viewers are unavailable.")
		return
	}
	viewer, err := h.deps.ActiveViewer(r.Context(), userID)
	if err != nil || viewer == nil {
		writeAdminsError(w, admins.ErrNotFound)
		return
	}
	if viewer.IsOwner {
		writeError(w, http.StatusBadRequest, "owner", "The owner already has every permission.")
		return
	}
	role, err := h.deps.Admins.Role(r.Context(), body.RoleID)
	if err != nil {
		writeAdminsError(w, err)
		return
	}
	if !admins.CanGrant(access.AdminsRole, owner, role) {
		writeAdminsError(w, admins.ErrNotAllowed)
		return
	}
	// Moving someone off a role they hold is also a grant decision.
	current, err := h.deps.Admins.RoleOf(r.Context(), userID)
	if err != nil && !errors.Is(err, admins.ErrNotFound) {
		writeAdminsError(w, err)
		return
	}
	if err == nil && !admins.CanGrant(access.AdminsRole, owner, current) {
		writeAdminsError(w, admins.ErrNotAllowed)
		return
	}
	if err := h.deps.Admins.SetMember(r.Context(), userID, role.ID); err != nil {
		writeAdminsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleAdminsMemberRemove(w http.ResponseWriter, r *http.Request) {
	r, unlock, ok := h.lockAdminChange(w, r)
	if !ok {
		return
	}
	defer unlock()

	userID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || userID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid", "invalid viewer")
		return
	}
	access, owner := adminsManager(r)
	if access.Admins && access.AdministratorID == userID {
		writeAdminsError(w, admins.ErrNotAllowed)
		return
	}
	current, err := h.deps.Admins.RoleOf(r.Context(), userID)
	if err != nil {
		writeAdminsError(w, err)
		return
	}
	if !admins.CanGrant(access.AdminsRole, owner, current) {
		writeAdminsError(w, admins.ErrNotAllowed)
		return
	}
	if err := h.deps.Admins.RemoveMember(r.Context(), userID); err != nil {
		writeAdminsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) lockAdminChange(w http.ResponseWriter, r *http.Request) (*http.Request, func(), bool) {
	if h.deps.Admins == nil {
		writeError(w, http.StatusNotFound, "not_found", "Administrator roles are unavailable.")
		return nil, nil, false
	}
	unlock, err := h.deps.Admins.Lock(r.Context())
	if err != nil {
		writeAdminsError(w, err)
		return nil, nil, false
	}
	access, _ := RequestAccess(r.Context())
	if !access.Owner {
		member, ok := h.adminsAccess(r, tokenFromRequest(r))
		if !ok || !member.role.Has("admins.manage") || member.id != access.AdministratorID {
			unlock()
			writeAdminsError(w, admins.ErrNotAllowed)
			return nil, nil, false
		}
		access.AdminsRole = member.role
		r = withAccess(r, access)
	}
	return r, unlock, true
}

func writeAdminsError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, admins.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "That role or member doesn't exist.")
	case errors.Is(err, admins.ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid", "A role needs a name of up to 40 characters and a #rrggbb colour.")
	case errors.Is(err, admins.ErrNotAllowed):
		writeError(w, http.StatusForbidden, "admins_forbidden", "You can't give out more than your own role allows.")
	default:
		writeError(w, http.StatusInternalServerError, "admins_unavailable", "Administrator roles couldn't be saved.")
	}
}
