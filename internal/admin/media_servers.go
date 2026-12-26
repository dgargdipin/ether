package admin

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaservers"
)

func (h *Handler) mediaServerRoutes(api func(string, http.HandlerFunc)) {
	if h.deps.MediaServers == nil {
		return
	}
	api("GET /api/media-servers", h.handleMediaServers)
	api("POST /api/media-servers", h.handleMediaServers)
	api("PUT /api/media-servers/{id}", h.handleMediaServer)
	api("DELETE /api/media-servers/{id}", h.handleMediaServer)
	api("PUT /api/media-servers/{id}/step-aside", h.handleMediaServerStepAside)
	api("POST /api/media-servers/{id}/sync", h.handleMediaServerRefresh)
	api("GET /api/media-servers/{id}/explain", h.handleMediaServerExplain)
}

func mediaServerOwner(w http.ResponseWriter, r *http.Request) bool {
	access, _ := RequestAccess(r.Context())
	if access.Owner {
		return true
	}
	writeError(w, http.StatusForbidden, "forbidden", "owner access required")
	return false
}

func mediaServerID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	if !mediaServerOwner(w, r) {
		return 0, false
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeMediaServer(w, nil, mediaservers.ErrInvalid)
		return 0, false
	}
	return id, true
}

func writeMediaServer(w http.ResponseWriter, value any, err error) {
	var rejection *mediaservers.Rejection
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, value)
	case errors.Is(err, core.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "server not found")
	case errors.Is(err, mediaservers.ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid", "invalid server settings")
	case errors.Is(err, mediaservers.ErrCredential):
		writeError(w, http.StatusBadRequest, "token", "server refused the credential")
	case errors.As(err, &rejection):
		writeError(w, http.StatusBadGateway, "rejected", rejection.Detail)
	default:
		writeError(w, http.StatusBadGateway, "unreachable", "could not complete the media server request")
	}
}

func (h *Handler) handleMediaServers(w http.ResponseWriter, r *http.Request) {
	if !mediaServerOwner(w, r) {
		return
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		list, err := h.deps.MediaServers.List(r.Context())
		writeMediaServer(w, list, err)
		return
	}
	h.saveMediaServer(w, r, 0)
}

func (h *Handler) handleMediaServer(w http.ResponseWriter, r *http.Request) {
	id, ok := mediaServerID(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodDelete {
		if err := h.deps.MediaServers.Remove(r.Context(), id); err != nil {
			writeMediaServer(w, nil, err)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
		return
	}
	h.saveMediaServer(w, r, id)
}

func (h *Handler) saveMediaServer(w http.ResponseWriter, r *http.Request, id int64) {
	var in mediaservers.Settings
	if err := decodeJSON(r, &in); err != nil {
		writeMediaServer(w, nil, mediaservers.ErrInvalid)
		return
	}
	v, err := h.deps.MediaServers.Save(r.Context(), id, in)
	writeMediaServer(w, v, err)
}

func (h *Handler) handleMediaServerStepAside(w http.ResponseWriter, r *http.Request) {
	id, ok := mediaServerID(w, r)
	if !ok {
		return
	}
	var in struct {
		StepAside *bool `json:"stepAside"`
	}
	if err := decodeJSON(r, &in); err != nil || in.StepAside == nil {
		writeMediaServer(w, nil, mediaservers.ErrInvalid)
		return
	}
	v, err := h.deps.MediaServers.SetStepAside(r.Context(), id, *in.StepAside)
	writeMediaServer(w, v, err)
}

func (h *Handler) handleMediaServerRefresh(w http.ResponseWriter, r *http.Request) {
	id, ok := mediaServerID(w, r)
	if !ok {
		return
	}
	v, err := h.deps.MediaServers.Refresh(r.Context(), id)
	writeMediaServer(w, v, err)
}

func (h *Handler) handleMediaServerExplain(w http.ResponseWriter, r *http.Request) {
	id, ok := mediaServerID(w, r)
	if !ok {
		return
	}
	key, err := core.ParseRatingKey(r.URL.Query().Get("key"))
	if err != nil {
		writeMediaServer(w, nil, mediaservers.ErrInvalid)
		return
	}
	v, err := h.deps.MediaServers.Explain(r.Context(), id, key)
	writeMediaServer(w, v, err)
}
