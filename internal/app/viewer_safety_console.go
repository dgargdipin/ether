package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/safety"
)

// The console's kids account, watch time and player messages, mounted at
// /ether/api/safety/viewers (the Viewers permission area).

func writeSafetyJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func safetyError(w http.ResponseWriter, status int, msg string) {
	writeSafetyJSON(w, status, map[string]string{"error": msg})
}

// viewerSafetyDetail is the profile drawer’s view of one viewer.
type viewerSafetyDetail struct {
	Kids                  kidsStatus          `json:"kids"`
	Watch                 *safety.WatchStatus `json:"watch,omitempty"`
	Changes               []string            `json:"changes,omitempty"`
	Parents               []viewerRef         `json:"parents"`
	ParentGroupIDs        []string            `json:"parentGroupIds,omitempty"`
	ParentChoices         []viewerRef         `json:"parentChoices,omitempty"`
	ContentGuideAvailable bool                `json:"contentGuideAvailable"`
}

func (a *App) contentGuidePluginAvailable(ctx context.Context) bool {
	_, available := a.parentsGuideDetailRoute(ctx)
	return available
}

func (a *App) viewerSafetyHandler() http.Handler {
	m := &route.Mux{}
	viewerID := func(w http.ResponseWriter, r *http.Request) (int64, bool) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			safetyError(w, http.StatusBadRequest, "invalid viewer")
			return 0, false
		}
		return id, true
	}
	decode := func(w http.ResponseWriter, r *http.Request, v any) bool {
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		d.DisallowUnknownFields()
		if err := d.Decode(v); err != nil {
			safetyError(w, http.StatusBadRequest, "invalid request")
			return false
		}
		return true
	}
	detail := func(w http.ResponseWriter, r *http.Request, id int64, changes []string) {
		u, p, kids, err := a.kidsStatusOf(r.Context(), id)
		if errors.Is(err, core.ErrNotFound) {
			safetyError(w, http.StatusNotFound, "no such viewer")
			return
		}
		if err != nil {
			safetyError(w, http.StatusInternalServerError, "could not read the viewer's limits")
			return
		}
		out := viewerSafetyDetail{Kids: kids, Changes: changes, Parents: []viewerRef{}, ContentGuideAvailable: a.contentGuidePluginAvailable(r.Context())}
		if !u.IsOwner && p.KidProfile {
			if watch, err := a.safety.WatchStatus(r.Context(), id, p, time.Now()); err == nil {
				out.Watch = &watch
			}
			parents, err := a.safety.ParentsOf(r.Context(), id)
			if err != nil {
				safetyError(w, http.StatusInternalServerError, "could not read the viewer's parents")
				return
			}
			out.Parents = a.viewerRefs(r.Context(), parents)
			out.ParentGroupIDs, err = a.safety.ParentGroupsOf(r.Context(), id)
			if err != nil {
				safetyError(w, http.StatusInternalServerError, "could not read the viewer's parents")
				return
			}
			viewers, err := a.users.Users(r.Context())
			if err != nil {
				safetyError(w, http.StatusInternalServerError, "could not read viewers")
				return
			}
			for _, candidate := range viewers {
				if candidate.ID != id && !candidate.IsOwner && !a.safety.Get(candidate.ID).KidProfile {
					out.ParentChoices = append(out.ParentChoices, viewerRef{ID: candidate.ID, Name: viewerDisplayName(&candidate)})
				}
			}
		}
		writeSafetyJSON(w, http.StatusOK, out)
	}
	m.HandleFunc("GET /{id}", func(w http.ResponseWriter, r *http.Request) {
		if id, ok := viewerID(w, r); ok {
			detail(w, r, id, nil)
		}
	})
	m.HandleFunc("POST /{id}/kids", func(w http.ResponseWriter, r *http.Request) {
		id, ok := viewerID(w, r)
		if !ok {
			return
		}
		// A viewer without a time zone uses the console's zone for daily limits.
		// The optional undo clears time limits that still match the kid defaults.
		var body struct {
			Enabled  bool   `json:"enabled"`
			Undo     bool   `json:"undo"`
			Age      string `json:"age"`
			TimeZone string `json:"timeZone"`
		}
		if !decode(w, r, &body) {
			return
		}
		if body.Age != "" && !slices.Contains(safety.KidsAgeGroups, body.Age) {
			safetyError(w, http.StatusBadRequest, "unknown age group")
			return
		}
		var changes []string
		var err error
		if body.Enabled {
			changes, err = a.enableKids(r.Context(), id, body.Age, body.TimeZone)
		} else {
			changes, err = a.disableKids(r.Context(), id, body.Undo)
		}
		switch {
		case errors.Is(err, core.ErrNotFound):
			safetyError(w, http.StatusNotFound, "no such viewer")
			return
		case errors.Is(err, errKidsOwner):
			safetyError(w, http.StatusBadRequest, err.Error())
			return
		case err != nil:
			safetyError(w, http.StatusBadRequest, err.Error())
			return
		}
		if changes == nil {
			changes = []string{}
		}
		detail(w, r, id, changes)
	})
	// The viewers who may change this Kids account's watch time, bedtime
	// and messages from their own account page. The list replaces the old
	// one; see setParents for the rules.
	m.HandleFunc("PUT /{id}/parents", func(w http.ResponseWriter, r *http.Request) {
		id, ok := viewerID(w, r)
		if !ok {
			return
		}
		var body struct {
			Parents  []int64   `json:"parents"`
			GroupIDs *[]string `json:"groupIds"`
		}
		if !decode(w, r, &body) {
			return
		}
		var rule parentRuleError
		switch err := a.setParents(r.Context(), id, body.Parents, body.GroupIDs); {
		case errors.Is(err, core.ErrNotFound):
			safetyError(w, http.StatusNotFound, "no such viewer")
			return
		case errors.As(err, &rule):
			safetyError(w, http.StatusBadRequest, rule.msg)
			return
		case err != nil:
			safetyError(w, http.StatusInternalServerError, "could not save the parents")
			return
		}
		detail(w, r, id, nil)
	})
	m.HandleFunc("POST /{id}/bonus", func(w http.ResponseWriter, r *http.Request) {
		id, ok := viewerID(w, r)
		if !ok {
			return
		}
		var body struct {
			Minutes int `json:"minutes"`
		}
		if !decode(w, r, &body) {
			return
		}
		u, err := a.users.User(r.Context(), id)
		if err != nil || u == nil {
			safetyError(w, http.StatusNotFound, "no such viewer")
			return
		}
		if u.IsOwner || !a.safety.Get(id).KidProfile {
			safetyError(w, http.StatusBadRequest, "the owner has no watch time limit")
			return
		}
		watch, err := a.safety.GrantBonus(r.Context(), id, a.safety.Get(id), body.Minutes, time.Now())
		if err != nil {
			safetyError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeSafetyJSON(w, http.StatusOK, watch)
	})
	m.HandleFunc("POST /{id}/message", func(w http.ResponseWriter, r *http.Request) {
		id, ok := viewerID(w, r)
		if !ok {
			return
		}
		var body struct {
			Message string `json:"message"`
			Stop    bool   `json:"stop"`
		}
		if !decode(w, r, &body) {
			return
		}
		text, valid := validStreamMessage(body.Message)
		if !valid {
			safetyError(w, http.StatusBadRequest, "write a message of 1 to 4096 characters")
			return
		}
		writeSafetyJSON(w, http.StatusOK, a.messageViewer(r.Context(), a.consoleActorID(r.Context()), id, text, body.Stop))
	})
	return m
}
