package silo

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// One device keeps a card on screen while another device plays on. Removing
// the old card must leave the newer progress on Home.
func TestDismissalKeepsNewerProgressFromAnotherDevice(t *testing.T) {
	viewer := &frontend.Viewer{ID: 5}
	movie := core.MovieKey(603)
	first, second := core.EpisodeKey(1399, 1, 1), core.EpisodeKey(1399, 1, 2)
	at := time.Date(2026, 12, 21, 9, 10, 52, 543987000, time.UTC)
	resume := func(key frontend.RatingKey, when time.Time) frontend.WatchStatus {
		return frontend.WatchStatus{Key: key, ViewOffset: 6 * time.Minute, Duration: time.Hour, LastViewedAt: when, UpdatedAt: when}
	}
	watched := func(key frontend.RatingKey, when time.Time) frontend.WatchStatus {
		return frontend.WatchStatus{Key: key, ViewCount: 1, Duration: time.Hour, LastViewedAt: when, UpdatedAt: when}
	}
	type home struct {
		current frontend.RatingKey
		states  map[frontend.RatingKey]frontend.WatchStatus
	}
	for _, tc := range []struct {
		name    string
		card    frontend.RatingKey
		surface string
		before  home
		after   *home
		removed bool
	}{
		{name: "movie unchanged", card: movie, surface: "continue_watching", removed: true,
			before: home{movie, map[frontend.RatingKey]frontend.WatchStatus{movie: resume(movie, at)}}},
		{name: "movie played further", card: movie, surface: "continue_watching",
			before: home{movie, map[frontend.RatingKey]frontend.WatchStatus{movie: resume(movie, at)}},
			after:  &home{movie, map[frontend.RatingKey]frontend.WatchStatus{movie: resume(movie, at.Add(time.Minute))}}},
		{name: "movie only rated", card: movie, surface: "continue_watching", removed: true,
			before: home{movie, map[frontend.RatingKey]frontend.WatchStatus{movie: resume(movie, at)}},
			after: &home{movie, map[frontend.RatingKey]frontend.WatchStatus{movie: {Key: movie, ViewOffset: 6 * time.Minute, Duration: time.Hour,
				LastViewedAt: at, UpdatedAt: at.Add(time.Minute), UserRating: 8}}}},
		{name: "episode unchanged", card: first, surface: "continue_watching", removed: true,
			before: home{first, map[frontend.RatingKey]frontend.WatchStatus{first: resume(first, at)}}},
		{name: "next episode started", card: first, surface: "continue_watching",
			before: home{first, map[frontend.RatingKey]frontend.WatchStatus{first: resume(first, at)}},
			after:  &home{second, map[frontend.RatingKey]frontend.WatchStatus{first: resume(first, at), second: resume(second, at.Add(time.Minute))}}},
		{name: "next up unchanged", card: first, surface: "next_up", removed: true,
			before: home{first, nil}},
		{name: "next up started", card: first, surface: "next_up",
			before: home{first, nil},
			after:  &home{first, map[frontend.RatingKey]frontend.WatchStatus{first: resume(first, at)}}},
		{name: "next up finished", card: first, surface: "next_up",
			before: home{first, nil},
			after:  &home{second, map[frontend.RatingKey]frontend.WatchStatus{first: watched(first, at)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := tc.before
			var removed frontend.RatingKey
			exp := frontendtest.Experience{
				RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
					title := &core.Title{Key: now.current, Type: core.TypeMovie, Title: "Example"}
					if now.current != movie {
						title.Type, title.ShowKey, title.Season = core.TypeEpisode, core.ShowKey(1399), 1
					}
					return []frontend.Row{{ID: "continue", Title: "Continue Watching", Purpose: frontend.RowContinue,
						Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: title}}}}, nil
				},
				UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
					return now.states, nil
				},
				RemoveFromContinueFunc: func(_ context.Context, _ *frontend.Viewer, key frontend.RatingKey) error {
					removed = key
					return nil
				},
			}
			inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, Experience: exp})
			if err != nil {
				t.Fatal(err)
			}
			call := func(method, path, body, device string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer grant")
				r.Header.Set("X-Silo-Device-Id", device)
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				return w
			}
			// The first device draws the card and keeps it.
			var page struct {
				Sections []struct {
					Items []struct {
						ID       string `json:"content_id"`
						Series   string `json:"series_id"`
						Progress string `json:"progress_updated_at"`
					} `json:"items"`
				} `json:"sections"`
			}
			if w := call("GET", "/api/v2/home/sections", "", "tv"); json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Sections) != 1 || len(page.Sections[0].Items) != 1 {
				t.Fatalf("home %d %s", w.Code, w.Body.String())
			}
			card := page.Sections[0].Items[0]
			if card.ID != ids.RatingKeyGUID(tc.card) {
				t.Fatalf("card = %+v", card)
			}
			body := `{"series_id":"` + card.Series + `"}`
			if tc.surface == "continue_watching" {
				body = `{"progress_updated_at":"` + card.Progress + `"}`
			}
			// Another device plays on.
			if tc.after != nil {
				now = *tc.after
			}
			if w := call("PUT", "/api/v2/home/dismissals/"+tc.surface+"/"+card.ID, body, "tv"); w.Code != 204 {
				t.Fatalf("dismiss %d %s", w.Code, w.Body.String())
			}
			if (removed == tc.card) != tc.removed {
				t.Fatalf("removed = %v, want applied %v", removed, tc.removed)
			}
			if w := call("PUT", "/api/v2/home/dismissals/"+tc.surface+"/"+card.ID, `{}`, "tv"); w.Code != 422 {
				t.Fatalf("missing anchor %d %s", w.Code, w.Body.String())
			}
		})
	}
}
