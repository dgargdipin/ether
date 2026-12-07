package admin

import (
	"context"
	"crypto/rand"
	"net/http"
	"sync"
	"time"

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
