package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/identity"
)

func (h *Handler) profileConsoleOwner(r *http.Request) bool {
	access, _ := RequestAccess(r.Context())
	if !access.Owner {
		return false
	}
	token := tokenFromRequest(r)
	return auth.IsOwnerSession(token) || core.IsGrantCredential(token)
}

func (h *Handler) profileGroupRoutes(api func(string, http.HandlerFunc)) {
	api("GET /api/viewer-groups", h.handleProfileGroups)
	api("POST /api/viewer-groups", h.handleProfileGroups)
	api("PUT /api/viewer-groups/{id}", h.handleProfileGroups)
	api("DELETE /api/viewer-groups/{id}", h.handleProfileGroups)
	api("PUT /api/users/{id}/profile-pin", h.handleProfilePIN)
}

type consoleProfileGroup struct {
	identity.ProfileGroup
	ParentOf []int64 `json:"parentOf,omitempty"`
}

func (h *Handler) handleProfileGroups(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.profileConsoleOwner(r) {
		profileConsoleProblem(w, r, http.StatusForbidden, "forbidden", "You do not have access to this setting.")
		return
	}
	g := h.deps.IdentityGrants
	if g == nil {
		writeProfileGroupError(w, r, core.ErrNotFound)
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		groups, err := g.ProfileGroups(ctx)
		if err != nil {
			writeProfileGroupError(w, r, err)
			return
		}
		var families map[string][]int64
		if h.deps.ParentGroupKids != nil {
			families, err = h.deps.ParentGroupKids(ctx)
			if err != nil {
				writeProfileGroupError(w, r, err)
				return
			}
		}
		out := make([]consoleProfileGroup, 0, len(groups))
		for _, group := range groups {
			out = append(out, consoleProfileGroup{ProfileGroup: group, ParentOf: families[group.ID]})
		}
		writeJSON(w, http.StatusOK, map[string]any{"groups": out})
		return
	}
	if r.Method == http.MethodDelete {
		raw := r.Header.Get("If-Match")
		rev, err := strconv.ParseInt(strings.Trim(raw, `"`), 10, 64)
		if err != nil || rev < 1 || raw != `"`+strconv.FormatInt(rev, 10)+`"` {
			writeProfileGroupError(w, r, identity.ErrProfileInput)
			return
		}
		if err = g.DeleteProfileGroup(ctx, id, rev); err != nil {
			writeProfileGroupError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
		return
	}
	var group identity.ProfileGroup
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&group); err != nil {
		writeProfileGroupError(w, r, identity.ErrProfileInput)
		return
	}
	group.ID = id
	group, err := g.SaveProfileGroup(ctx, group)
	if err != nil {
		writeProfileGroupError(w, r, err)
		return
	}
	status := http.StatusOK
	if r.Method == http.MethodPost {
		status = http.StatusCreated
	}
	writeJSON(w, status, group)
}

func (h *Handler) handleProfilePIN(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.profileConsoleOwner(r) {
		profileConsoleProblem(w, r, http.StatusForbidden, "forbidden", "You do not have access to this setting.")
		return
	}
	id, ok := lifecycleID(w, r)
	if !ok {
		return
	}
	if h.deps.IdentityGrants == nil {
		writeProfileGroupError(w, r, core.ErrNotFound)
		return
	}
	var input struct {
		PIN json.RawMessage `json:"pin"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&input); err != nil {
		writeProfileGroupError(w, r, identity.ErrProfileInput)
		return
	}
	var pin *string
	if err := json.Unmarshal(input.PIN, &pin); err != nil {
		writeProfileGroupError(w, r, identity.ErrProfileInput)
		return
	}
	if err := h.deps.IdentityGrants.SetProfilePIN(r.Context(), id, pin); err != nil {
		writeProfileGroupError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"pinRequired": pin != nil})
}

func profileConsoleProblem(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	text := rowtext.Template(message).Render(rowtext.Locale(r.Header.Get("Accept-Language")), message)
	writeError(w, status, code, text)
}

func writeProfileGroupError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, identity.ErrProfileInput):
		profileConsoleProblem(w, r, http.StatusBadRequest, "invalid_request", "Check the information and try again.")
	case errors.Is(err, identity.ErrProfileRevision):
		profileConsoleProblem(w, r, http.StatusConflict, "revision_conflict", "This group changed. Open it again.")
	case errors.Is(err, identity.ErrProfileGroupPIN):
		profileConsoleProblem(w, r, http.StatusConflict, "pin_required_for_group", "Set a PIN before adding this profile.")
	case errors.Is(err, core.ErrNotFound):
		profileConsoleProblem(w, r, http.StatusNotFound, "not_found", "This is no longer available.")
	default:
		profileConsoleProblem(w, r, http.StatusServiceUnavailable, "resource_capacity", "The server is busy. Try again shortly.")
	}
}
