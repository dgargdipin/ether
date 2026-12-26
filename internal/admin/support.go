package admin

import (
	"errors"
	"net/http"
	"regexp"

	"github.com/braedonsaunders/ether/internal/diagnostics"
)

var supportID = regexp.MustCompile(`^[0-9a-f]{32}$`)
var supportReportID = regexp.MustCompile(`^VD-[23456789A-HJ-NP-Z]{4}$`)

type supportObservation struct {
	diagnostics.Observation
	TextKey string `json:"textKey"`
}

type supportCaptureResponse struct {
	diagnostics.CaptureView
	// Include catalogue keys in the console response alongside the recorded facts.
	Observations []supportObservation `json:"observations"`
	ProblemID    string               `json:"problemId,omitempty"`
}

func supportCapturePayload(view diagnostics.CaptureView) supportCaptureResponse {
	out := supportCaptureResponse{
		CaptureView:  view,
		Observations: make([]supportObservation, 0, len(view.Observations)),
	}
	for _, o := range view.Observations {
		out.Observations = append(out.Observations, supportObservation{
			Observation: o,
			TextKey:     diagnostics.ObservationText(o),
		})
	}
	return out
}

func (h *Handler) support() *diagnostics.Recorder {
	return h.deps.Support
}

func (h *Handler) handleSupportDevices(w http.ResponseWriter, r *http.Request) {
	rec := h.support()
	if rec == nil {
		writeError(w, http.StatusNotFound, "not_found", "no such API endpoint")
		return
	}
	h.refreshSupportDevices(r, rec)
	writeJSON(w, http.StatusOK, map[string]any{"devices": rec.Devices()})
}

func (h *Handler) refreshSupportDevices(r *http.Request, rec *diagnostics.Recorder) {
	if err := rec.RefreshDevices(r.Context()); err != nil {
		h.log.WarnContext(r.Context(), "support: recent playback devices unavailable", "err", err)
	}
}

func (h *Handler) handleSupportCreate(w http.ResponseWriter, r *http.Request) {
	rec := h.support()
	if rec == nil {
		writeError(w, http.StatusNotFound, "not_found", "no such API endpoint")
		return
	}
	var in diagnostics.StartIn
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", "the request body must be a JSON object")
		return
	}
	if in.DeviceID != "" {
		h.refreshSupportDevices(r, rec)
	}
	view, err := rec.Start(tokenFromRequest(r), in)
	if err != nil {
		writeSupportErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, supportCapturePayload(view))
}

func (h *Handler) handleSupportGet(w http.ResponseWriter, r *http.Request) {
	rec, id, ok := h.supportCapture(w, r)
	if !ok {
		return
	}
	view, err := rec.Get(tokenFromRequest(r), id)
	if access, _ := RequestAccess(r.Context()); access.Owner && errors.Is(err, diagnostics.ErrNotFound) {
		view, err = rec.ClientCapture(r.Context(), id)
	}
	if err != nil {
		writeSupportErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, supportCapturePayload(view))
}

func (h *Handler) handleSupportDevice(w http.ResponseWriter, r *http.Request) {
	rec, id, ok := h.supportCapture(w, r)
	if !ok {
		return
	}
	var body struct {
		DeviceID string `json:"deviceId"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", "the request body must be a JSON object")
		return
	}
	h.refreshSupportDevices(r, rec)
	view, err := rec.SelectDevice(tokenFromRequest(r), id, body.DeviceID)
	if err != nil {
		writeSupportErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, supportCapturePayload(view))
}

func (h *Handler) handleSupportFlags(w http.ResponseWriter, r *http.Request) {
	rec, id, ok := h.supportCapture(w, r)
	if !ok {
		return
	}
	var in diagnostics.FinishIn
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", "the request body must be a JSON object")
		return
	}
	if err := rec.SetFlags(tokenFromRequest(r), id, in); err != nil {
		writeSupportErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleSupportFinish(w http.ResponseWriter, r *http.Request) {
	rec, id, ok := h.supportCapture(w, r)
	if !ok {
		return
	}
	var in diagnostics.FinishIn
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", "the request body must be a JSON object")
		return
	}
	in.SetFlags = true
	view, err := rec.Finish(tokenFromRequest(r), id, in)
	if err != nil {
		writeSupportErr(w, err)
		return
	}
	out := supportCapturePayload(view)
	if view.State == "finished" && h.deps.RecordedProblem != nil {
		if out.ProblemID, err = h.deps.RecordedProblem(r.Context(), view); err != nil {
			h.log.WarnContext(r.Context(), "support: recording not saved as a problem", "err", err)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleSupportDiscard(w http.ResponseWriter, r *http.Request) {
	rec, id, ok := h.supportCapture(w, r)
	if !ok {
		return
	}
	if err := rec.Discard(tokenFromRequest(r), id); err != nil {
		writeSupportErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleSupportArchive(w http.ResponseWriter, r *http.Request) {
	rec, id, ok := h.supportCapture(w, r)
	if !ok {
		return
	}
	blob, err := rec.Archive(tokenFromRequest(r), id)
	if access, _ := RequestAccess(r.Context()); access.Owner && errors.Is(err, diagnostics.ErrNotFound) {
		blob, err = rec.ClientArchive(r.Context(), id)
	}
	if err != nil {
		writeSupportErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="ether-support.zip"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(blob)
}

func (h *Handler) supportCapture(w http.ResponseWriter, r *http.Request) (*diagnostics.Recorder, string, bool) {
	rec := h.support()
	if rec == nil {
		writeError(w, http.StatusNotFound, "not_found", "no such API endpoint")
		return nil, "", false
	}
	id := r.PathValue("id")
	access, _ := RequestAccess(r.Context())
	readReport := access.Owner && (r.Method == http.MethodGet || r.Method == http.MethodHead) && supportReportID.MatchString(id)
	if !supportID.MatchString(id) && !readReport {
		writeSupportErr(w, diagnostics.ErrNotFound)
		return nil, "", false
	}
	return rec, id, true
}

func writeSupportErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, diagnostics.ErrStaleDevice):
		writeError(w, http.StatusConflict, "stale_device", "that device is not in the recent list")
	case errors.Is(err, diagnostics.ErrTooMany):
		writeError(w, http.StatusTooManyRequests, "too_many", "too many support captures are already open")
	case errors.Is(err, diagnostics.ErrNotRecording):
		writeError(w, http.StatusConflict, "not_recording", "that capture is not recording")
	case errors.Is(err, diagnostics.ErrNotFound):
		writeError(w, http.StatusNotFound, "recording_unavailable", "This recording is no longer available. Start a new one.")
	default:
		writeError(w, http.StatusInternalServerError, "support_failed", "Ether could not complete the recording request. Try again.")
	}
}
