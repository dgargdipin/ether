package vela

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// Live TV recording from the guide (features.liveRecording). Every route is
// scoped to the signed-in viewer: the owner can always record, another
// viewer only when the owner turned on "Can record" for them.

const (
	maxLiveRecordingWindow     = 7 * 24 * time.Hour
	liveRecordingMutationBound = 30 * time.Second
)

func (i *instance) liveRecorder() (frontend.LiveRecorder, bool) {
	if i.host.LiveTV == nil {
		return nil, false
	}
	rec, ok := i.host.LiveTV.(frontend.LiveRecorder)
	return rec, ok
}

// liveRecordingFeature advertises recording for this viewer. It is absent
// (not false) on a server without a recorder interface, like other optional
// features older clients ignore.
func (i *instance) liveRecordingFeature(r *http.Request, v *frontend.Viewer, live bool) (object, bool) {
	rec, ok := i.liveRecorder()
	if !ok {
		return nil, false
	}
	out := object{"version": 2, "bodylessDelete": true, "available": false, "series": false}
	_, rules := rec.(frontend.LiveRecordingRuleCreator)
	out["rules"] = rules
	out["reason"] = "not_allowed"
	if live && v != nil {
		switch err := rec.LiveRecordAccess(r.Context(), v); {
		case err == nil:
			delete(out, "reason")
			out["available"], out["series"] = true, true
		case errors.Is(err, frontend.ErrLiveRecordingOff):
			out["reason"] = "dvr_off"
		}
	}
	return out, true
}

func (i *instance) liveRecordingViewer(w http.ResponseWriter, r *http.Request) (frontend.LiveRecorder, *frontend.Viewer, bool) {
	v, _, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return nil, nil, false
	}
	rec, ok := i.liveRecorder()
	if !ok || !i.liveTVAvailable(r.Context(), v) {
		i.unavailable(w, r)
		return nil, nil, false
	}
	if err := rec.LiveRecordAccess(r.Context(), v); err != nil {
		liveRecordingFail(w, r, err)
		return nil, nil, false
	}
	return rec, v, true
}

func liveRecordingFail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, frontend.ErrLiveRecordingOff), errors.Is(err, frontend.ErrLiveRecordingNotAllowed):
		problem(w, http.StatusForbidden, "policy", "feature_unavailable")
	case errors.Is(err, frontend.ErrLiveRecordingElsewhere):
		w.Header().Set("Retry-After", "1")
		problemMessage(w, http.StatusConflict, "conflict", "recording_elsewhere", err.Error())
	case errors.Is(err, frontend.ErrNotFound):
		problem(w, http.StatusNotFound, "not-found", "not_found")
	case errors.Is(err, frontend.ErrLiveRecordingInvalid):
		// Scheduling refusals ("the programme has ended", "a film has no
		// series to record") are the request's fault, and their text is
		// already written for people.
		problemMessage(w, http.StatusBadRequest, "request", "recording_refused", err.Error())
	default:
		fail(w, err, r)
	}
}

func liveRecordingWire(rec frontend.LiveRecording) object {
	out := object{
		"id": rec.ID, "programmeId": rec.ProgrammeID, "channelId": rec.ChannelID, "name": rec.Title,
		"start": rec.Start.UTC().Format(time.RFC3339), "end": rec.End.UTC().Format(time.RFC3339), "status": rec.Status,
	}
	if rec.RuleID != "" {
		out["ruleId"] = rec.RuleID
	}
	return out
}

func liveRecordingRuleWire(rule frontend.LiveRecordingRule) object {
	out := object{"id": rule.ID, "name": rule.Title}
	if rule.ChannelID != "" {
		out["channelId"] = rule.ChannelID
	}
	if rule.ProgrammeID != "" {
		out["programmeId"] = rule.ProgrammeID
	}
	return out
}

// GET /live/recordings?from=&until=
func (i *instance) liveRecordings(w http.ResponseWriter, r *http.Request) {
	rec, v, ok := i.liveRecordingViewer(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	from, e1 := time.Parse(time.RFC3339, q.Get("from"))
	until, e2 := time.Parse(time.RFC3339, q.Get("until"))
	if e1 != nil || e2 != nil || !until.After(from) || until.Sub(from) > maxLiveRecordingWindow {
		problem(w, http.StatusBadRequest, "request", "invalid_window")
		return
	}
	items, rules, err := rec.LiveRecordings(r.Context(), v, from, until)
	if err != nil {
		liveRecordingFail(w, r, err)
		return
	}
	outItems := make([]object, 0, len(items))
	for _, item := range items {
		outItems = append(outItems, liveRecordingWire(item))
	}
	outRules := make([]object, 0, len(rules))
	for _, rule := range rules {
		outRules = append(outRules, liveRecordingRuleWire(rule))
	}
	w.Header().Set("Cache-Control", "private, no-store")
	send(w, http.StatusOK, object{"items": outItems, "rules": outRules})
}

// POST /live/recordings {programmeId, series}
func (i *instance) recordLive(w http.ResponseWriter, r *http.Request) {
	rec, v, ok := i.liveRecordingViewer(w, r)
	if !ok {
		return
	}
	var b struct {
		ProgrammeID string `json:"programmeId"`
		Series      bool   `json:"series"`
	}
	if body(r, &b) != nil || strings.TrimSpace(b.ProgrammeID) == "" {
		problem(w, http.StatusBadRequest, "request", "invalid_request")
		return
	}
	if b.Series {
		rule, err := rec.RecordLiveSeries(r.Context(), v, b.ProgrammeID)
		if err != nil {
			liveRecordingFail(w, r, err)
			return
		}
		send(w, http.StatusOK, object{"rule": liveRecordingRuleWire(rule)})
		return
	}
	job, err := rec.RecordLiveProgramme(r.Context(), v, b.ProgrammeID)
	if err != nil {
		liveRecordingFail(w, r, err)
		return
	}
	send(w, http.StatusOK, object{"recording": liveRecordingWire(job)})
}

// POST /live/recording-rules {programmeId}
func (i *instance) createLiveRecordingRule(w http.ResponseWriter, r *http.Request) {
	rec, v, ok := i.liveRecordingViewer(w, r)
	if !ok {
		return
	}
	creator, ok := rec.(frontend.LiveRecordingRuleCreator)
	if !ok {
		i.unavailable(w, r)
		return
	}
	var b struct {
		ProgrammeID string `json:"programmeId"`
	}
	if body(r, &b) != nil || strings.TrimSpace(b.ProgrammeID) == "" {
		problem(w, http.StatusBadRequest, "request", "invalid_request")
		return
	}
	result, err := creator.CreateLiveRecordingRule(r.Context(), v, b.ProgrammeID)
	if errors.Is(err, frontend.ErrLiveProgrammeEnded) {
		problemMessage(w, http.StatusBadRequest, "request", "programme_ended", err.Error())
		return
	}
	if err != nil {
		liveRecordingFail(w, r, err)
		return
	}
	out := object{"rule": liveRecordingRuleWire(result.Rule)}
	if result.Recording != nil {
		out["recording"] = liveRecordingWire(*result.Recording)
	} else {
		out["outcome"] = result.Outcome
	}
	send(w, http.StatusOK, out)
}

// DELETE /live/recordings/{id}
func (i *instance) cancelLiveRecording(w http.ResponseWriter, r *http.Request) {
	rec, v, ok := i.liveRecordingViewer(w, r)
	if !ok {
		return
	}
	if err := rec.CancelLiveRecording(r.Context(), v, r.PathValue("id")); err != nil {
		liveRecordingFail(w, r, err)
		return
	}
	send(w, http.StatusOK, object{"accepted": true})
}

// DELETE /live/recording-rules/{id}
func (i *instance) deleteLiveRecordingRule(w http.ResponseWriter, r *http.Request) {
	rec, v, ok := i.liveRecordingViewer(w, r)
	if !ok {
		return
	}
	if err := rec.DeleteLiveRecordingRule(r.Context(), v, r.PathValue("id")); err != nil {
		liveRecordingFail(w, r, err)
		return
	}
	send(w, http.StatusOK, object{"accepted": true})
}
