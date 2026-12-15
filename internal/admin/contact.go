package admin

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contactinfo"
)

func (h *Handler) handleOwnerContact(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"contact": config.PublicOwner(h.deps.Config.Read().Server.Contact),
	})
}

type ViewerContacts interface {
	Get(context.Context, int64) (contactinfo.Viewer, error)
	Save(context.Context, int64, contactinfo.Viewer) (contactinfo.Viewer, error)
}

func (h *Handler) handleMeContactInfo(w http.ResponseWriter, r *http.Request) {
	viewer, err := h.portalViewer(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "Sign in to edit your contact info.")
		return
	}
	h.viewerContactInfo(w, r, viewer.ID)
}

func (h *Handler) handleViewerContactInfo(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner || access.Admins {
		writeError(w, http.StatusForbidden, "forbidden", "Only the server owner can see viewer contact info.")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid", "Choose a viewer.")
		return
	}
	h.viewerContactInfo(w, r, id)
}

func (h *Handler) viewerContactInfo(w http.ResponseWriter, r *http.Request, id int64) {
	w.Header().Set("Cache-Control", "no-store")
	if h.deps.ViewerContacts == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Contact info is unavailable.")
		return
	}
	var v contactinfo.Viewer
	var err error
	if r.Method == http.MethodPut {
		if !csrfOK(r) {
			writeError(w, http.StatusForbidden, "csrf", "Request rejected.")
			return
		}
		var body *contactinfo.Viewer
		if decodeJSON(r, &body) != nil || body == nil {
			writeError(w, http.StatusBadRequest, "invalid", "Enter contact info to save.")
			return
		}
		v, err = h.deps.ViewerContacts.Save(r.Context(), id, *body)
	} else {
		v, err = h.deps.ViewerContacts.Get(r.Context(), id)
	}
	var validation contactinfo.ValidationError
	switch {
	case errors.As(err, &validation):
		fields := make([]FieldError, 0, len(validation))
		for _, field := range validation {
			fields = append(fields, FieldError{Field: field.Field, Message: field.Message})
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]any{"code": "validation", "message": "Check your contact info.", "fields": fields},
		})
	case errors.Is(err, contactinfo.ErrViewer):
		writeError(w, http.StatusNotFound, "not_found", "Viewer unavailable.")
	case err != nil:
		writeError(w, http.StatusInternalServerError, "contact_info", "Contact info is unavailable.")
	default:
		writeJSON(w, http.StatusOK, v)
	}
}
