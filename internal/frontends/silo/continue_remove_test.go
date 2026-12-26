package silo

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

// The app only offers "Remove from Continue Watching" on a card with
// progress_updated_at; a movie has no series to fall back on.
func TestContinueWatchingMovieCarriesProgressTime(t *testing.T) {
	viewer := &frontend.Viewer{ID: 5}
	key := frontend.RatingKey(1000000000000001)
	at := time.Date(2026, 12, 21, 9, 10, 52, 543000000, time.UTC)
	exp := frontendtest.Experience{
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			return []frontend.Row{{
				ID: "continue", Title: "Continue Watching", Purpose: frontend.RowContinue,
				Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &core.Title{Key: key, Title: "I Play Rocky", Type: "movie", Runtime: 2 * time.Hour}}},
			}}, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{key: {Key: key, ViewOffset: 6 * time.Minute, UpdatedAt: at}}, nil
		},
	}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, Experience: exp})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/v2/home/sections", nil)
	r.Header.Set("Authorization", "Bearer grant")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, `"item_source":"in_progress"`) || !strings.Contains(body, `"progress_updated_at":"2026-12-21T09:10:52.543Z"`) {
		t.Fatalf("continue card %d %s", w.Code, body)
	}
}
