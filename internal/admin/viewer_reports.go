package admin

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/problems"
)

type ViewerReports interface {
	ReportablePlays(context.Context, int64) ([]core.ReportablePlay, error)
	ReportPlay(context.Context, *core.Viewer, string, string, string) error
}

func (h *Handler) viewerReports(w http.ResponseWriter, r *http.Request) {
	viewer, err := h.portalViewer(r)
	if err != nil {
		writeError(w, 401, "unauthorized", "Sign in to send a report.")
		return
	}
	if h.deps.ViewerReports == nil {
		writeError(w, 503, "unavailable", "Reports are unavailable.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		plays, err := h.deps.ViewerReports.ReportablePlays(r.Context(), viewer.ID)
		if err != nil {
			writeError(w, 500, "internal", "Couldn't load your recent plays.")
			return
		}
		writeJSON(w, 200, map[string]any{"plays": plays})
		return
	}
	if !csrfOK(r) {
		writeError(w, 403, "csrf", "Open your account page again and retry.")
		return
	}
	var in struct {
		PlayID string `json:"playId"`
		Reason string `json:"reason"`
		Note   string `json:"note"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if decodeJSON(r, &in) != nil || in.PlayID == "" || len(in.PlayID) > 200 ||
		problems.ViewerReportReasons[in.Reason] == "" || utf8.RuneCountInString(in.Note) > 280 {
		writeError(w, 400, "invalid", "Choose a recent play and a reason. Keep your note under 281 characters.")
		return
	}
	err = h.deps.ViewerReports.ReportPlay(r.Context(), viewer, in.PlayID, in.Reason, strings.TrimSpace(in.Note))
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, core.ErrNotFound):
		writeError(w, 404, "not_found", "That play isn't in your recent history.")
	case errors.Is(err, problems.ErrDuplicateReport):
		writeError(w, 409, "already_reported", err.Error())
	case errors.Is(err, problems.ErrReportLimit):
		writeError(w, 429, "rate_limited", err.Error())
	default:
		h.log.Warn("viewer report failed", "err", err)
		writeError(w, 500, "internal", "Your report couldn't be sent. Try again.")
	}
}
