package admin

import (
	"context"
	"net/http"
	"slices"
	"strconv"
)

type viewerSkinSettings interface {
	ProfileDefaultVelaSkin(context.Context, int64) (string, error)
	SetProfileDefaultVelaSkin(context.Context, int64, string, string) (bool, error)
}

type viewerSkinSetting struct {
	DefaultVelaSkinID string `json:"defaultVelaSkinId"`
}

func (h *Handler) handleViewerSkin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if access, _ := RequestAccess(r.Context()); !access.Owner {
		writeError(w, http.StatusForbidden, "forbidden", "You do not have access to this setting.")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "bad_id", "Choose a viewer.")
		return
	}
	service, ok := h.deps.Users.(viewerSkinSettings)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Vela skins unavailable")
		return
	}
	ctx := r.Context()
	current, err := service.ProfileDefaultVelaSkin(ctx, id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if r.Method != http.MethodPut {
		writeJSON(w, http.StatusOK, viewerSkinSetting{DefaultVelaSkinID: current})
		return
	}
	var input struct {
		DefaultVelaSkinID *string `json:"defaultVelaSkinId"`
	}
	if err := decodeJSON(r, &input); err != nil || input.DefaultVelaSkinID == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "Check the information and try again.")
		return
	}
	if !matchViewerSettings(w, r, func() (string, error) { return current, nil }) {
		return
	}
	skin := *input.DefaultVelaSkinID
	if skin != "" && skin != "cinematic" {
		if h.deps.VelaSkins == nil {
			writeError(w, http.StatusServiceUnavailable, "unavailable", "Vela skins unavailable")
			return
		}
		skins, err := h.deps.VelaSkins.ListSkins(ctx)
		if err != nil {
			h.writeVelaSkinError(w, err)
			return
		}
		if !slices.ContainsFunc(skins, func(s VelaSkin) bool { return s.ID == skin }) {
			writeError(w, http.StatusBadRequest, "invalid_request", "Check the information and try again.")
			return
		}
	}
	saved, err := service.SetProfileDefaultVelaSkin(ctx, id, current, skin)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if !saved {
		writeError(w, http.StatusPreconditionFailed, "precondition_failed", "These settings have changed. Review the current settings before trying again.")
		return
	}
	setAuditNote(r, "", map[string]any{"viewerId": id, "defaultVelaSkinId": skin})
	writeJSON(w, http.StatusOK, viewerSkinSetting{DefaultVelaSkinID: skin})
}
