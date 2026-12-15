package plex

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// Give metadata (including authentication and rendering) a total budget.
// A context cancels SQLite lock waits, but it cannot interrupt a blocked OS
// call. TimeoutHandler can still reply, and the slot follows the actual
// handler so stuck calls cannot accumulate unboundedly.
func boundedMetadataReads(next http.Handler) http.Handler {
	const budget = 15 * time.Second
	const maxInFlight = 64
	active := make(chan struct{}, maxInFlight)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parent := r.Context()
		deadline := time.Now().Add(budget)
		if earlier, ok := parent.Deadline(); ok && earlier.Before(deadline) {
			deadline = earlier
		}
		handler := http.TimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			select {
			case active <- struct{}{}:
				defer func() { <-active }()
			default:
				writeHTTPError(w, http.StatusServiceUnavailable)
				return
			}
			ctx, cancel := context.WithDeadline(parent, deadline)
			defer cancel()
			next.ServeHTTP(w, req.WithContext(ctx))
		}), time.Until(deadline), http.StatusText(http.StatusServiceUnavailable))
		// A disconnected client still cancels the inner handler, letting it
		// record the cancelled request. Only the hard deadline cuts off our
		// wait for that cleanup, so it also covers a stuck driver call.
		handler.ServeHTTP(w, r.WithContext(context.WithoutCancel(parent)))
	})
}

func isMetadataRead(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	key, ok := strings.CutPrefix(r.URL.Path, "/library/metadata/")
	if !ok {
		return false
	}
	if strings.HasPrefix(key, "plex:/") {
		return true
	}
	_, tail, child := strings.Cut(key, "/")
	if !child {
		return key != ""
	}
	switch tail {
	case "tree", "children", "allLeaves", "grandchildren", "related", "similar", "onDeck", "parent", "grandparent":
		return true
	}
	return false
}
