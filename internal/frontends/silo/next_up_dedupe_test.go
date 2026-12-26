package silo

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func TestNextUpDropsShowsAlreadyInContinueWatching(t *testing.T) {
	viewer := &frontend.Viewer{ID: 5}
	episode := func(show int64, number int) frontend.Title {
		return frontend.Title{Key: core.EpisodeKey(show, 1, number), Type: core.TypeEpisode, ShowKey: core.ShowKey(show), Season: 1, Episode: number, Title: "Episode"}
	}
	movie := frontend.Title{Key: core.MovieKey(603), Type: core.TypeMovie, Title: "Movie"}
	resuming := []frontend.Title{episode(1, 3), movie}
	// Every show with an episode waiting; the Home row holds the first two.
	waiting := []frontend.Title{episode(1, 4), episode(2, 9), episode(3, 1), episode(4, 1)}
	var fillErr error
	exp := frontendtest.Experience{
		RowsFunc: func(_ context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
			if req.Purpose == frontend.RowNextUp {
				if fillErr != nil {
					return nil, fillErr
				}
				return []frontend.Row{{ID: "home.ondeck", Purpose: frontend.RowNextUp, Items: waiting[:min(req.Limit, len(waiting))]}}, nil
			}
			rows := []frontend.Row{{ID: "next", Title: "Next Up", Purpose: frontend.RowNextUp, Items: waiting[:min(2, len(waiting))]}}
			if len(resuming) > 0 {
				rows = append([]frontend.Row{{ID: "continue", Title: "Continue Watching", Purpose: frontend.RowContinue, Items: resuming}}, rows...)
			}
			return rows, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return nil, nil
		},
	}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}, Experience: exp})
	if err != nil {
		t.Fatal(err)
	}
	type section struct {
		Type  string `json:"section_type"`
		Limit int    `json:"item_limit"`
		Total int    `json:"total_count"`
		Items []struct {
			ID string `json:"content_id"`
		} `json:"items"`
	}
	check := func(path string, want map[string][]frontend.Title) {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer grant")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		var page struct {
			Sections []section `json:"sections"`
			Included []section `json:"included_sections"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		sections := page.Sections
		if page.Included != nil {
			if len(page.Sections) != len(page.Included) {
				t.Fatalf("%s: layout %+v, included %+v", path, page.Sections, page.Included)
			}
			sections = page.Included
		}
		if len(sections) != len(want) {
			t.Fatalf("%s: sections = %+v", path, sections)
		}
		for _, s := range sections {
			var got, expected []string
			for _, item := range s.Items {
				got = append(got, item.ID)
			}
			for _, title := range want[s.Type] {
				expected = append(expected, ids.RatingKeyGUID(title.Key))
			}
			if !slices.Equal(got, expected) || s.Limit != len(expected) || s.Total != 0 && s.Total != len(expected) {
				t.Fatalf("%s: %s = %+v, want %v", path, s.Type, s, expected)
			}
		}
	}
	// The show being watched leaves and the next waiting show takes its place.
	filled := map[string][]frontend.Title{"continue_watching": resuming, "next_up": {waiting[1], waiting[2]}}
	check("/api/v2/home/sections", filled)
	check("/api/v2/home/layout?include_items=2", filled)

	// The other shows still appear when the free places cannot be filled.
	fillErr = errors.New("unavailable")
	check("/api/v2/home/sections?item_limit=9", map[string][]frontend.Title{"continue_watching": resuming, "next_up": {waiting[1]}})
	fillErr = nil

	// Its episode finished, the show is back in Next Up.
	resuming = []frontend.Title{movie}
	check("/api/v2/home/sections?item_limit=10", map[string][]frontend.Title{"continue_watching": resuming, "next_up": {waiting[0], waiting[1]}})

	// Nothing else is waiting.
	resuming, waiting = []frontend.Title{episode(1, 3)}, []frontend.Title{episode(1, 4)}
	check("/api/v2/home/sections?item_limit=11", map[string][]frontend.Title{"continue_watching": resuming})
}
