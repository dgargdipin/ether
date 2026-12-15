package admin

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
)

type collectionRebuilds struct {
	mu   sync.Mutex
	jobs map[string]*collectionRebuild
}

type collectionRebuild struct {
	id      string
	done    chan struct{}
	spec    *core.CollectionSpec
	err     error
	expires time.Time
}

func (h *Handler) handleRebuildCollection(w http.ResponseWriter, r *http.Request) {
	spec, err := h.deps.Collections.GetSpec(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	token := h.startCollectionRebuild(spec.ID)
	if token == "" {
		writeError(w, http.StatusServiceUnavailable, "busy", "too many collection rebuilds are running")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"job": token, "id": spec.ID})
}

func (h *Handler) startCollectionRebuild(id string) string {
	jobs := &h.rebuilds
	jobs.mu.Lock()
	defer jobs.mu.Unlock()
	active := 0
	now := time.Now()
	for token, job := range jobs.jobs {
		select {
		case <-job.done:
			if now.After(job.expires) {
				delete(jobs.jobs, token)
			}
		default:
			if job.id == id {
				return token
			}
			active++
		}
	}
	if active >= 4 {
		return ""
	}
	if jobs.jobs == nil {
		jobs.jobs = make(map[string]*collectionRebuild)
	}
	token := rand.Text()
	job := &collectionRebuild{id: id, done: make(chan struct{})}
	jobs.jobs[token] = job
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		job.spec, job.err = h.deps.Collections.Rebuild(ctx, id)
		if job.err == nil {
			h.invalidateOwnerRows()
		}
		job.expires = time.Now().Add(5 * time.Minute)
		close(job.done)
	}()
	return token
}

func (h *Handler) handleCollectionRebuildStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	h.rebuilds.mu.Lock()
	job := h.rebuilds.jobs[r.URL.Query().Get("job")]
	h.rebuilds.mu.Unlock()
	if job == nil || job.id != r.PathValue("id") {
		writeError(w, http.StatusNotFound, "not_found", "rebuild job not found")
		return
	}
	if r.URL.Query().Get("wait") == "1" {
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-job.done:
		case <-r.Context().Done():
			return
		case <-timer.C:
		}
	}
	select {
	case <-job.done:
		if job.err != nil {
			h.writeServiceError(w, job.err)
			return
		}
		s := job.spec
		writeJSON(w, http.StatusOK, map[string]any{"itemCount": s.ItemCount, "lastBuiltAt": s.LastBuiltAt, "warnings": s.Warnings})
	default:
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "running"})
	}
}

// collectionMemberEditor adds and removes a collection's titles by hand
// (collections.Service.EditMembers).
type collectionMemberEditor interface {
	EditMembers(ctx context.Context, id string, add, remove, restore []core.RatingKey) (*collections.MemberEdit, error)
}

// handleCollectionMembers adds titles to a collection and removes titles
// from it, then returns the saved collection.
func (h *Handler) handleCollectionMembers(w http.ResponseWriter, r *http.Request) {
	editor, ok := h.deps.Collections.(collectionMemberEditor)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Collections cannot be edited here")
		return
	}
	var input struct {
		Add     []string `json:"add"`
		Remove  []string `json:"remove"`
		Restore []string `json:"restore"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&input); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_members", "Send the titles to add, remove, or restore")
		return
	}
	if len(input.Add)+len(input.Remove)+len(input.Restore) == 0 || len(input.Add)+len(input.Remove)+len(input.Restore) > 2000 {
		writeError(w, http.StatusBadRequest, "invalid_members", "Choose between 1 and 2000 titles")
		return
	}
	parse := func(raw []string) ([]core.RatingKey, bool) {
		out := make([]core.RatingKey, 0, len(raw))
		for _, s := range raw {
			key, err := core.ParseRatingKey(s)
			if err != nil || !key.IsTitleKey() {
				return nil, false
			}
			out = append(out, key)
		}
		return out, true
	}
	add, okAdd := parse(input.Add)
	remove, okRemove := parse(input.Remove)
	restore, okRestore := parse(input.Restore)
	if !okAdd || !okRemove || !okRestore {
		writeError(w, http.StatusBadRequest, "invalid_members", "Only movies and shows can be added, removed, or restored")
		return
	}
	edit, err := editor.EditMembers(r.Context(), r.PathValue("id"), add, remove, restore)
	if err != nil {
		var invalid interface{ InvalidFields() map[string]string }
		var conflict interface{ Conflict() bool }
		switch {
		case errors.Is(err, core.ErrNotFound):
			writeError(w, http.StatusNotFound, "not_found", "Collection not found")
		case errors.As(err, &invalid), errors.As(err, &conflict), errors.Is(err, context.DeadlineExceeded):
			h.writeServiceError(w, err)
		default:
			h.log.Warn("admin: edit collection titles", "err", err)
			writeError(w, http.StatusInternalServerError, "internal", "Could not edit the collection")
		}
		return
	}
	writeJSON(w, http.StatusOK, edit)
}
