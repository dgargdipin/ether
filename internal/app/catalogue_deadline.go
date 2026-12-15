package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
	"golang.org/x/sync/semaphore"
)

// Only buffer finite catalogue responses. Playback, exports and event streams
// need to keep writing as data arrives and have their own deadlines.
func catalogueDeadline(surface string, next http.Handler, admission *semaphore.Weighted) http.Handler {
	budget := 15 * time.Second
	if surface == "console" {
		// The preview may wait for the viewer's first personalization model.
		budget = 45 * time.Second
	}
	queued := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if admission != nil {
			perftrace.CataloguePhase(r.Context(), "admission")
			if err := admission.Acquire(r.Context(), 1); err != nil {
				http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
				return
			}
			// Release when the handler actually exits, including after a timeout.
			defer admission.Release(1)
		}
		if surface != "console" {
			r = r.WithContext(store.WithCatalogueRead(r.Context()))
		}
		perftrace.CataloguePhase(r.Context(), "handler")
		next.ServeHTTP(w, r)
	})
	bounded := http.TimeoutHandler(queued, budget, http.StatusText(http.StatusGatewayTimeout))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if catalogueDeadlineRoute(surface, r) {
			ctx, cancel := context.WithTimeout(r.Context(), budget)
			defer cancel()
			bounded.ServeHTTP(w, r.WithContext(ctx))
			if outcome, ok := ctx.Value(catalogueOutcomeKey{}).(*catalogueOutcome); ok {
				switch {
				case errors.Is(ctx.Err(), context.DeadlineExceeded):
					outcome.reason = "catalogue_deadline"
				case errors.Is(ctx.Err(), context.Canceled):
					outcome.reason = "request_canceled"
				}
			}
			return
		}
		next.ServeHTTP(w, r)
	})
}

func catalogueDeadlineRoute(surface string, r *http.Request) bool {
	path := r.URL.Path
	if surface == "console" {
		return r.Method == http.MethodPost && strings.HasPrefix(path, "/ether/api/pages/") && strings.HasSuffix(path, "/preview")
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch surface {
	case "plex":
		return path == "/library/sections" || strings.HasPrefix(path, "/library/sections/") ||
			path == "/hubs" || strings.HasPrefix(path, "/hubs/") ||
			(strings.HasPrefix(path, "/library/metadata/") && (strings.HasSuffix(path, "/children") || strings.HasSuffix(path, "/allLeaves")))
	case "jellyfin", "emby":
		path = strings.TrimPrefix(strings.ToLower(path), "/"+surface+"/")
		path = strings.TrimPrefix(path, "/")
		return path == "userviews" || path == "items" || path == "items/latest" ||
			path == "items/resume" || path == "useritems/resume" || path == "shows/nextup" ||
			(strings.HasPrefix(path, "shows/") && (strings.HasSuffix(path, "/seasons") || strings.HasSuffix(path, "/episodes"))) ||
			(strings.HasPrefix(path, "users/") && (strings.HasSuffix(path, "/items") || strings.HasSuffix(path, "/views") ||
				strings.HasSuffix(path, "/items/latest") || strings.HasSuffix(path, "/items/resume")))
	case "silo":
		path = strings.TrimPrefix(path, "/silo")
		return path == "/api/v2/catalog" || path == "/api/v2/user/libraries" ||
			path == "/api/v2/home/sections" || strings.HasPrefix(path, "/api/v2/home/sections/") ||
			strings.HasPrefix(path, "/api/v2/library/") || strings.HasPrefix(path, "/api/v2/catalog/series/")
	case "vela":
		path = strings.TrimPrefix(path, "/vela/v0")
		return path == "/bootstrap" || path == "/libraries" || strings.HasPrefix(path, "/libraries/") ||
			path == "/rows" || strings.HasPrefix(path, "/rows/") ||
			(strings.HasPrefix(path, "/titles/") && strings.HasSuffix(path, "/children"))
	case "stremio":
		// The first component after the mount is the credential.
		_, resource, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(path, "/stremio/"), "/"), "/")
		return strings.HasPrefix(resource, "catalog/")
	case "xtream":
		return strings.TrimPrefix(path, "/xtream") == "/player_api.php"
	}
	return false
}
