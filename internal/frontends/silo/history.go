package silo

import (
	"net/http"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
)

// Profile > History reads GET /api/v2/history. Without it the app shows
// "item not found". Each title appears once, at its latest view, newest first.
func (i *instance) historyRoutes() error {
	return i.router.Handle("GET", "/api/v2/history", http.HandlerFunc(i.history))
}

// historyBatch is the most rows one history store read returns.
const historyBatch = 500

func (i *instance) history(w http.ResponseWriter, r *http.Request) {
	v, credential, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	src, ok := i.host.Experience.(interface{ StateSource() frontend.State })
	if !ok {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	store, ok := src.StateSource().(frontend.HistoryStore)
	if !ok {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	query := r.URL.Query()
	limit, err := paging.ParseLimit(query.Get("limit"), 40, 200)
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	offset, err := paging.ParseOffset(query.Get("cursor"), limit)
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	// The cursor counts raw history rows. Titles viewed again keep only their
	// latest view, so a page reads on until it has limit distinct titles and
	// the next page starts at the first row that adds one.
	seen := map[frontend.RatingKey]bool{}
	for pos := 0; pos < offset; {
		want := min(historyBatch, offset-pos)
		batch, err := store.QueryHistory(r.Context(), frontend.HistoryQuery{UserID: v.ID, Offset: pos, Limit: want})
		if err != nil {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
		for _, e := range batch {
			seen[e.Key] = true
		}
		pos += len(batch)
		if len(batch) < want {
			break
		}
	}
	page := frontend.PersonalListPage{}
	watches := map[string]frontend.HistoryEntry{}
	pos, more := offset, false
scan:
	for {
		batch, err := store.QueryHistory(r.Context(), frontend.HistoryQuery{UserID: v.ID, Offset: pos, Limit: historyBatch})
		if err != nil {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
		for _, e := range batch {
			if seen[e.Key] {
				pos++
				continue
			}
			if len(page.Keys) >= limit {
				more = true
				break scan
			}
			pos++
			seen[e.Key] = true
			page.Keys = append(page.Keys, e.Key)
			watches[ids.RatingKeyGUID(e.Key)] = e
		}
		if len(batch) < historyBatch {
			break
		}
	}
	items, err := i.personalCards(r, v, credential, frontend.PersonalList("history"), page)
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	for _, it := range items {
		card, ok := it.(map[string]any)
		if !ok {
			continue
		}
		id, _ := card["content_id"].(string)
		e, ok := watches[id]
		if !ok {
			continue
		}
		duration := 0.0
		if rt, ok := card["runtime"].(int); ok {
			duration = float64(rt * 60)
		}
		card["watch"] = map[string]any{
			"media_item_id":    id,
			"watched_at":       e.ViewedAt.UTC().Format(time.RFC3339),
			"duration_seconds": duration,
			"completed":        e.Completed,
		}
	}
	pageInfo := map[string]any{"has_more": more, "next_cursor": nil}
	if more {
		pageInfo["next_cursor"] = strconv.Itoa(pos)
	}
	reply(w, http.StatusOK, map[string]any{"items": items, "page": pageInfo})
}
