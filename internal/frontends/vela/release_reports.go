package vela

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func (i *instance) releaseReports(w http.ResponseWriter, r *http.Request) {
	viewer, _, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		plays, err := i.host.ViewerReports.ReportablePlays(r.Context(), viewer.ID)
		if err != nil {
			fail(w, err, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(object{"plays": plays})
		return
	}
	var in struct {
		PlayID string `json:"playId"`
		Reason string `json:"reason"`
		Note   string `json:"note"`
	}
	if body(r, &in) != nil {
		problemMessage(w, 400, "request", "invalid_report", frontend.ErrInvalidViewerReport.Error())
		return
	}
	err = i.host.ViewerReports.ReportPlay(r.Context(), viewer, in.PlayID, in.Reason, in.Note)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, frontend.ErrInvalidViewerReport):
		problemMessage(w, 400, "request", "invalid_report", frontend.ErrInvalidViewerReport.Error())
	case errors.Is(err, frontend.ErrNotFound):
		problemMessage(w, 404, "request", "play_not_found", "That play isn’t in your recent history.")
	case errors.Is(err, frontend.ErrDuplicateViewerReport):
		problemMessage(w, 409, "request", "already_reported", frontend.ErrDuplicateViewerReport.Error())
	case errors.Is(err, frontend.ErrViewerReportLimit):
		problemMessage(w, 429, "request", "report_limit", frontend.ErrViewerReportLimit.Error())
	default:
		fail(w, err, r)
	}
}
