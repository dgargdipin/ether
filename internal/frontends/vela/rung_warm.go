package vela

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func (i *instance) warmRung(w http.ResponseWriter, r *http.Request) {
	_, s := i.session(w, r)
	if s == nil {
		return
	}
	var request struct {
		Height  *int `json:"height"`
		Variant *int `json:"variant"`
	}
	if body(r, &request) != nil || (request.Height == nil) == (request.Variant == nil) ||
		request.Height != nil && *request.Height <= 0 || request.Variant != nil && *request.Variant < 0 {
		problem(w, http.StatusBadRequest, "request", "invalid_request")
		return
	}
	id := r.PathValue("id")
	var track string
	if request.Variant != nil {
		track = "variant:" + strconv.Itoa(*request.Variant)
	} else {
		track = "height:" + strconv.Itoa(*request.Height)
	}
	ignored := func(reason, detail string) {
		response := object{"warming": false, "reason": reason}
		if detail != "" {
			response["detail"] = detail
		} else {
			detail = reason
		}
		count := s.warmRefusals.Add(1)
		slog.Debug("Vela rung warm refused", "session", id, "track", track, "detail", detail)
		if count == 5 {
			slog.Warn("Vela rung warm repeatedly refused", "session", id, "track", track, "detail", detail, "consecutive", count)
		}
		send(w, http.StatusAccepted, response)
	}
	if !s.commandMu.TryLock() {
		ignored("warm_unavailable", "command_busy")
		return
	}
	commandLocked := true
	defer func() {
		if commandLocked {
			s.commandMu.Unlock()
		}
	}()

	s.mu.Lock()
	paths, _ := s.plan["paths"].([]object)
	path := selectedPlaybackPath(s.plan, paths)
	ladder, _ := s.plan["ladder"].([]ladderVariant)
	master, _ := path["url"].(string)
	available := s.ended.IsZero() && !s.stopping && path["adaptive"] == true && len(ladder) > 1
	s.mu.Unlock()
	if !available {
		ignored("adaptive_unavailable", "")
		return
	}
	var index int
	if request.Variant != nil {
		index = *request.Variant
	} else {
		index = slices.IndexFunc(ladder, func(v ladderVariant) bool { return v.Height == *request.Height })
	}
	if index < 0 || index >= len(ladder) {
		ignored("variant_unavailable", "")
		return
	}
	variant := ladder[index]
	track = variant.id
	if variant.Copy {
		ignored("warm_not_needed", "")
		return
	}

	hs, found := i.host.Sessions.TranscodeFor(r.Context(), id)
	warmer, supported := hs.(interface {
		WarmRung(context.Context, string) (string, string)
	})
	source, hasMaster := i.host.Sessions.(frontend.VelaMasterLadder)
	if !found || !supported || !hasMaster {
		ignored("adaptive_unavailable", "")
		return
	}
	u, err := url.Parse(master)
	if err != nil {
		ignored("adaptive_unavailable", "")
		return
	}
	current := source.VelaMasterRungs(id, hs, u.Query())
	if !slices.ContainsFunc(current, func(rung frontend.HLSRung) bool { return rung.ID == variant.id }) {
		ignored("variant_unavailable", "")
		return
	}
	// The transcoder owns warm admission. Let another hint reach it while
	// this request waits for its speculative encoder to launch.
	commandLocked = false
	s.commandMu.Unlock()
	reason, detail := warmer.WarmRung(r.Context(), variant.id)
	if reason != "" {
		ignored(reason, detail)
		return
	}
	s.warmRefusals.Store(0)
	response := object{"warming": true}
	if detail == "replaced" {
		response["replaced"] = true
	}
	send(w, http.StatusAccepted, response)
}
