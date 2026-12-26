package silo

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type historyState struct {
	core.State
	rows []frontend.HistoryEntry
	user int64
}

func (s *historyState) QueryHistory(_ context.Context, q frontend.HistoryQuery) ([]frontend.HistoryEntry, error) {
	s.user = q.UserID
	rows := s.rows[min(q.Offset, len(s.rows)):]
	// The history store caps one read at 500 rows.
	return rows[:min(q.Limit, len(rows), 500)], nil
}
func (s *historyState) HistoryByID(context.Context, int64, int64) (frontend.HistoryEntry, error) {
	return frontend.HistoryEntry{}, frontend.ErrNotFound
}
func (s *historyState) DeleteHistory(context.Context, int64, int64) error { return nil }

type historyExperience struct {
	frontendtest.Experience
	state *historyState
}

func (e historyExperience) StateSource() core.State { return e.state }

func TestProfileHistoryListsEachTitleOnceNewestFirst(t *testing.T) {
	v := &frontend.Viewer{ID: 7}
	dune, gun := frontend.RatingKey(1000000000000001), frontend.RatingKey(1000000000000002)
	at := time.Date(2026, 12, 21, 14, 3, 59, 0, time.UTC)
	state := &historyState{rows: []frontend.HistoryEntry{
		{Key: dune, ViewedAt: at, Completed: true},
		{Key: gun, ViewedAt: at.Add(-time.Hour)},
		{Key: dune, ViewedAt: at.Add(-2 * time.Hour)},
	}}
	titles := map[frontend.RatingKey]frontend.Title{dune: {Key: dune, Title: "Dune", Type: "movie"}, gun: {Key: gun, Title: "Top Gun", Type: "movie"}}
	exp := historyExperience{state: state, Experience: frontendtest.Experience{
		ItemFunc: func(_ context.Context, r frontend.ItemRequest) (frontend.ItemDetail, error) {
			return frontend.ItemDetail{Title: titles[r.Key]}, nil
		},
	}}
	host := frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return v, nil }}, Experience: exp, IDs: ids.Codecs{Allocator: fileIDs{}}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/v2/history?limit=40", nil)
	r.Header.Set("Authorization", "Bearer grant")
	r.Header.Set("X-Silo-Device-Id", "tv")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("history: %d %s", w.Code, w.Body.String())
	}
	var got struct {
		Items []struct {
			Title string `json:"title"`
			Watch struct {
				MediaItemID string `json:"media_item_id"`
				WatchedAt   string `json:"watched_at"`
				Completed   bool   `json:"completed"`
			} `json:"watch"`
		} `json:"items"`
		Page struct {
			HasMore    bool    `json:"has_more"`
			NextCursor *string `json:"next_cursor"`
		} `json:"page"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if state.user != 7 {
		t.Fatalf("history read for viewer %d", state.user)
	}
	if len(got.Items) != 2 || got.Items[0].Title != "Dune" || got.Items[1].Title != "Top Gun" {
		t.Fatalf("items = %+v", got.Items)
	}
	first := got.Items[0].Watch
	if first.MediaItemID != ids.RatingKeyGUID(dune) || first.WatchedAt != "2026-12-21T14:03:59Z" || !first.Completed {
		t.Fatalf("watch = %+v", first)
	}
	if got.Page.HasMore || got.Page.NextCursor != nil {
		t.Fatalf("page = %+v", got.Page)
	}
}

// historyPages reads every page of /api/v2/history at the given page size and
// returns the titles in order.
func historyPages(t *testing.T, rows []frontend.HistoryEntry, limit int) []string {
	t.Helper()
	v := &frontend.Viewer{ID: 7}
	state := &historyState{rows: rows}
	exp := historyExperience{state: state, Experience: frontendtest.Experience{
		ItemFunc: func(_ context.Context, r frontend.ItemRequest) (frontend.ItemDetail, error) {
			return frontend.ItemDetail{Title: frontend.Title{Key: r.Key, Title: strconv.FormatInt(int64(r.Key), 10), Type: "movie"}}, nil
		},
	}}
	host := frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return v, nil }}, Experience: exp, IDs: ids.Codecs{Allocator: fileIDs{}}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	var titles []string
	cursor := ""
	for range 100 {
		url := "/api/v2/history?limit=" + strconv.Itoa(limit)
		if cursor != "" {
			url += "&cursor=" + cursor
		}
		r := httptest.NewRequest("GET", url, nil)
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("history: %d %s", w.Code, w.Body.String())
		}
		var got struct {
			Items []struct {
				Title string `json:"title"`
			} `json:"items"`
			Page struct {
				HasMore    bool    `json:"has_more"`
				NextCursor *string `json:"next_cursor"`
			} `json:"page"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		for _, it := range got.Items {
			titles = append(titles, it.Title)
		}
		if !got.Page.HasMore {
			return titles
		}
		if got.Page.NextCursor == nil || len(got.Items) == 0 {
			t.Fatalf("page after %v: has_more without a cursor or items", titles)
		}
		cursor = *got.Page.NextCursor
	}
	t.Fatal("history never reached its last page")
	return nil
}

func TestProfileHistoryPagesPastRepeatedViews(t *testing.T) {
	dune, gun, rocky := frontend.RatingKey(1000000000000001), frontend.RatingKey(1000000000000002), frontend.RatingKey(1000000000000003)
	var rows []frontend.HistoryEntry
	for range 9 {
		rows = append(rows, frontend.HistoryEntry{Key: dune})
	}
	rows = append(rows, frontend.HistoryEntry{Key: gun}, frontend.HistoryEntry{Key: rocky})
	got := historyPages(t, rows, 2)
	want := []string{"1000000000000001", "1000000000000002", "1000000000000003"}
	if !slices.Equal(got, want) {
		t.Fatalf("titles = %v, want %v", got, want)
	}
}

func TestProfileHistoryHidesRepeatsBeyondOneStoreRead(t *testing.T) {
	dune := frontend.RatingKey(1000000000000001)
	rows := []frontend.HistoryEntry{{Key: dune}}
	for n := range 599 {
		rows = append(rows, frontend.HistoryEntry{Key: frontend.RatingKey(1000000000001000 + n)})
	}
	rows = append(rows, frontend.HistoryEntry{Key: dune}, frontend.HistoryEntry{Key: frontend.RatingKey(1000000000000002)})
	got := historyPages(t, rows, 200)
	if len(got) != 601 {
		t.Fatalf("got %d titles, want 601", len(got))
	}
	seen := map[string]bool{}
	for _, title := range got {
		if seen[title] {
			t.Fatalf("%s listed twice", title)
		}
		seen[title] = true
	}
	if got[600] != "1000000000000002" {
		t.Fatalf("last title = %s", got[600])
	}
}
