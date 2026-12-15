package admin

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
)

func (h *Handler) handleDirectoryLink(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner {
		writeError(w, http.StatusForbidden, "forbidden", "Only the owner can manage directory accounts.")
		return
	}
	viewer, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || viewer <= 0 {
		writeError(w, http.StatusNotFound, "not_found", "Viewer not found.")
		return
	}
	local := h.deps.LocalIdentity
	if local == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Directory accounts are unavailable.")
		return
	}
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		status, err := local.DirectoryLinkStatus(ctx, viewer)
		if err != nil {
			writeDirectoryLinkError(w, err)
			return
		}
		providers := []SignInChoice{}
		if status.CanLink || status.Link != nil {
			if h.deps.SignInPlugins != nil {
				plugins, err := h.deps.SignInPlugins(ctx)
				if err != nil {
					writeDirectoryLinkError(w, err)
					return
				}
				configuredProviders := h.deps.Config.Read().SignInProviders
				for _, plugin := range plugins {
					for _, configured := range configuredProviders {
						if configured.PluginID == plugin.ID {
							providers = append(providers, plugin)
							break
						}
					}
				}
			}
		}
		writeJSON(w, http.StatusOK, struct {
			identity.DirectoryLinkStatus
			Providers []SignInChoice `json:"providers"`
		}{status, providers})
	case http.MethodPost:
		var body struct {
			PluginID string `json:"pluginId"`
			Username string `json:"username"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid", "Choose a provider and enter a username.")
			return
		}
		status, err := local.DirectoryLinkStatus(ctx, viewer)
		if err != nil || !status.CanLink {
			if err == nil {
				err = identity.ErrDirectoryLinkConflict
			}
			writeDirectoryLinkError(w, err)
			return
		}
		account, err := local.FindDirectoryAccount(ctx, body.PluginID, body.Username)
		if err != nil {
			writeDirectoryLinkError(w, err)
			return
		}
		if !account.Active {
			writeJSON(w, http.StatusOK, map[string]bool{"active": false})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"active": true, "externalId": account.ExternalID, "displayName": account.DisplayName, "email": account.Email})
	case http.MethodPut:
		var body struct {
			PluginID   string `json:"pluginId"`
			ExternalID string `json:"externalId"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid", "Choose a directory account.")
			return
		}
		if err := local.LinkDirectoryAccount(ctx, viewer, body.PluginID, body.ExternalID); err != nil {
			writeDirectoryLinkError(w, err)
			return
		}
		h.noteDirectoryChange(r, viewer, map[string]string{"provider": body.PluginID})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case http.MethodDelete:
		if err := local.UnlinkDirectoryAccount(ctx, viewer); err != nil {
			writeDirectoryLinkError(w, err)
			return
		}
		h.noteDirectoryChange(r, viewer, nil)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (h *Handler) noteDirectoryChange(r *http.Request, viewer int64, details any) {
	target := r.PathValue("id")
	if status, err := h.deps.LocalIdentity.DirectoryLinkStatus(r.Context(), viewer); err == nil && status.ViewerName != "" {
		target = status.ViewerName
	}
	setAuditNote(r, target, details)
}

func writeDirectoryLinkError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, core.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "Viewer not found.")
	case errors.Is(err, identity.ErrDirectoryLinkConflict):
		writeError(w, http.StatusConflict, "directory_link_conflict", "This directory account cannot be linked to this viewer.")
	default:
		writeError(w, http.StatusServiceUnavailable, "directory_unavailable", "Could not reach the directory. Try again.")
	}
}
