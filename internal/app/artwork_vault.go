package app

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/lru"
)

func (a *App) registerArtworkStorage(mux *route.Mux) {
	mux.HandleFunc("GET /artwork", func(w http.ResponseWriter, r *http.Request) {
		storage, err := a.images.ArtworkStorage(r.Context())
		if err != nil {
			http.Error(w, "Could not read artwork storage", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(storage)
	})
	mux.HandleFunc("PUT /artwork", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			FixedBytes *int64 `json:"fixedBytes"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body) != nil ||
			body.FixedBytes == nil || *body.FixedBytes < 0 || *body.FixedBytes > 1<<50 {
			http.Error(w, "Choose a valid artwork budget", http.StatusBadRequest)
			return
		}
		storage, err := a.images.ArtworkStorage(r.Context())
		if err != nil {
			http.Error(w, "Could not read artwork storage", http.StatusServiceUnavailable)
			return
		}
		if storage.Locked {
			http.Error(w, "The artwork budget is set by the environment", http.StatusConflict)
			return
		}
		if err := a.images.SetArtworkBudget(r.Context(), *body.FixedBytes); err != nil {
			http.Error(w, "Could not save artwork budget", http.StatusInternalServerError)
			return
		}
		a.invalidateCacheSnapshots()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /artwork/clear-working", func(w http.ResponseWriter, r *http.Request) {
		err := a.images.ClearWorkingArtwork(r.Context())
		a.invalidateCacheSnapshots()
		if err != nil {
			http.Error(w, "Could not clear working artwork", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// homeArtworkTitles is the bounded set of titles this process has shown on
// a Home screen. It is memory only: a Home read writes nothing. The vault
// marks an image kept when it is first served for one of these titles, and a
// kept image stays kept, so the set need not outlive the process.
type homeArtworkTitles struct {
	mu   sync.Mutex
	keys *lru.Cache[core.RatingKey, struct{}]
}

const homeArtworkTitlesMax = 50_000

func (h *homeArtworkTitles) add(keys []core.RatingKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.keys == nil {
		h.keys = lru.New(lru.Options[core.RatingKey, struct{}]{MaxEntries: homeArtworkTitlesMax})
	}
	for _, k := range keys {
		h.keys.Add(k, struct{}{})
	}
}

func (h *homeArtworkTitles) has(keys ...core.RatingKey) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.keys == nil {
		return false
	}
	for _, k := range keys {
		if _, ok := h.keys.Get(k); ok {
			return true
		}
	}
	return false
}

func (a *App) keepArtwork(ctx context.Context, key core.RatingKey) bool {
	switch key.Kind() {
	case core.KindCollection, core.KindSmart:
		return true
	}
	parent := key
	if key.Kind() == core.KindSeason {
		parent = key.Parent()
	}
	if key.Kind() == core.KindEpisode {
		parent = key.Parent().Parent()
	}
	if a.homeArtwork.has(key, parent) {
		return true
	}
	if a.db == nil {
		return false
	}
	return (a.catalog != nil && a.catalog.HasArrTitle(ctx, key, parent)) ||
		(a.state != nil && a.state.HasViewingActivity(ctx, key, parent)) ||
		(a.watchlist != nil && a.watchlist.ContainsForAnyViewer(ctx, key, parent)) ||
		(a.collections != nil && a.collections.HasStoredMember(ctx, key, parent))
}

// rememberHomeArtwork notes which titles Home showed, in memory only. The
// image itself is fetched when a client asks for it.
func (a *App) rememberHomeArtwork(_ context.Context, rows []frontend.Row) {
	if a.images == nil {
		return
	}
	var keys []core.RatingKey
	for _, row := range rows {
		for _, title := range row.Items {
			if title.Key != 0 {
				keys = append(keys, title.Key)
			}
		}
		for _, entry := range row.Entries {
			if entry.Title != nil && entry.Title.Key != 0 {
				keys = append(keys, entry.Title.Key)
			}
		}
	}
	a.homeArtwork.add(keys)
}
