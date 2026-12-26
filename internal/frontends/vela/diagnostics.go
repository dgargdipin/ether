package vela

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
)

func (i *instance) clientDiagnostics(w http.ResponseWriter, r *http.Request) {
	token, ok := authhdr.Bearer(r.Header.Get("Authorization"))
	if !ok {
		problem(w, http.StatusUnauthorized, "auth", "unauthorized")
		return
	}
	resolver, ok := i.host.Identity.(frontend.GrantDeviceIdentity)
	if !ok {
		problem(w, http.StatusForbidden, "auth", "device_forbidden")
		return
	}
	viewer, device, _, err := resolver.ResolveGrantDevice(r.Context(), token, "")
	if err != nil || viewer == nil {
		problem(w, http.StatusUnauthorized, "auth", "unauthorized")
		return
	}
	claims := r.Header.Values("X-Vela-Device-Id")
	if len(claims) != 1 || claims[0] == "" || claims[0] != device.ID {
		problem(w, http.StatusForbidden, "auth", "device_forbidden")
		return
	}
	reports := i.host.ClientDiagnostics
	if reports == nil {
		problem(w, http.StatusServiceUnavailable, "unavailable", "diagnostics_unavailable")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, reports.ClientReportPolicy().MaxBytes))
	var maxBytes *http.MaxBytesError
	if errors.As(err, &maxBytes) {
		problem(w, http.StatusRequestEntityTooLarge, "request", "report_too_large")
		return
	}
	if err != nil {
		problem(w, http.StatusBadRequest, "request", "invalid_report")
		return
	}
	receipt, err := reports.RecordClient(r.Context(), frontend.ClientReportSubmission{
		DeviceKey: frontend.PlaybackClientID("vela", device.ID), ViewerID: viewer.ID,
		ViewerName: viewer.Username, Credential: token, Body: raw,
	})
	var limited frontend.ClientReportRateLimit
	switch {
	case err == nil:
		send(w, http.StatusCreated, receipt)
	case errors.As(err, &limited):
		seconds := (limited.RetryAfter + time.Second - 1) / time.Second
		w.Header().Set("Retry-After", strconv.FormatInt(int64(seconds), 10))
		problem(w, http.StatusTooManyRequests, "capacity", "try_again_later")
	case errors.Is(err, frontend.ErrInvalidClientReport):
		problem(w, http.StatusBadRequest, "request", "invalid_report")
	case errors.Is(err, frontend.ErrClientReportsUnavailable):
		problem(w, http.StatusServiceUnavailable, "unavailable", "diagnostics_unavailable")
	default:
		problem(w, http.StatusInternalServerError, "server", "could_not_save_report")
	}
}
