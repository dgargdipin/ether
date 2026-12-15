package silo

import (
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func (i *instance) notInterestedCapability(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	allowed := i.host.Experience != nil
	state := "available"
	if !allowed {
		state = "not_configured"
	}
	reply(w, http.StatusOK, map[string]any{"revision": "ether-not-interested-v1", "state": state, "allowed": allowed})
}

func (i *instance) notInterestedItem(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	entry, err := i.host.Experience.NotInterestedItem(r.Context(), v, device(r), key)
	if err != nil {
		personalItemError(w, err)
		return
	}
	if entry.Key != key {
		http.NotFound(w, r)
		return
	}
	if entry.AddedAt.IsZero() {
		http.Error(w, "Timestamp unavailable", http.StatusServiceUnavailable)
		return
	}
	reply(w, http.StatusOK, map[string]any{"item_id": ids.RatingKeyGUID(entry.Key), "marked_at": entry.AddedAt.UTC().Format(time.RFC3339Nano)})
}

func (i *instance) notInterestedList(w http.ResponseWriter, r *http.Request) {
	i.personalList(w, r, frontend.NotInterestedList)
}

func (i *instance) notInterestedRoutes() error {
	for _, route := range []struct {
		path    string
		handler http.HandlerFunc
	}{
		{"/api/v2/capabilities/not-interested", i.notInterestedCapability},
		{"/api/v2/not-interested", i.notInterestedList},
		{"/api/v2/not-interested/{id}", i.notInterestedItem},
	} {
		if err := i.router.Handle(http.MethodGet, route.path, route.handler); err != nil {
			return err
		}
	}
	return nil
}
