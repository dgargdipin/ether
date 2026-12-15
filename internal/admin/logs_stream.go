package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Subscribe before taking the snapshot: IDs let the console discard overlap.
// Queues are bounded and a slow reader reconnects for a fresh snapshot.
func (h *Handler) handleLogsStream(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		return
	}
	filter := logFilterFromQuery(r.URL.Query())
	ch := make(chan LogEntry, 128)
	h.logs.mu.Lock()
	if h.logs.subs == nil {
		h.logs.subs = make(map[chan LogEntry]struct{})
	}
	h.logs.subs[ch] = struct{}{}
	h.logs.mu.Unlock()
	defer func() {
		h.logs.mu.Lock()
		delete(h.logs.subs, ch)
		h.logs.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	send := func(kind string, data any) bool {
		body, err := json.Marshal(data)
		if err != nil {
			return false
		}
		_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, body)
		fl.Flush()
		return err == nil
	}
	snapshot := func() bool {
		return send("snapshot", h.logs.snapshot(1000, filter))
	}
	if !snapshot() {
		return
	}
	beat := time.NewTicker(25 * time.Second)
	defer beat.Stop()
	facets := time.NewTicker(2 * time.Second)
	defer facets.Stop()
	dirty := false
	for {
		select {
		case <-r.Context().Done():
			return
		case e, ok := <-ch:
			if !ok {
				return
			}
			if e.ID == 0 {
				dirty = false
				if !snapshot() {
					return
				}
				continue
			}
			dirty = true
			if !filter.matches(e) {
				continue
			}
			if !send("entry", map[string]any{"entry": e, "total": h.logs.Len()}) {
				return
			}
		case <-facets.C:
			if dirty {
				dirty = false
				if !send("facets", h.logs.snapshot(0, filter).logSummary) {
					return
				}
			}
		case <-beat.C:
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			fl.Flush()
		}
	}
}
