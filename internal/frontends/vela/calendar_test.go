package vela

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/calendar"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type velaCalendarMirror struct {
	calendar.Catalog
	entries []catalog.ScheduleEntry
}

func (m velaCalendarMirror) CalendarWindowSelected(_ context.Context, _, _ time.Time, _ int, _ bool, selectTitles func([]frontend.Title) ([]frontend.Title, error), selectEntries func([]catalog.ScheduleEntry) ([]catalog.ScheduleEntry, error)) ([]catalog.ScheduleEntry, error) {
	titles := make([]frontend.Title, 0, len(m.entries))
	byKey := map[frontend.RatingKey]catalog.ScheduleEntry{}
	for _, e := range m.entries {
		titles = append(titles, e.Title)
		byKey[e.Title.Key] = e
	}
	selected, err := selectTitles(titles)
	var entries []catalog.ScheduleEntry
	for _, title := range selected {
		entries = append(entries, byKey[title.Key])
	}
	if err != nil {
		return nil, err
	}
	return selectEntries(entries)
}

func (m velaCalendarMirror) CalendarRootsWindow(ctx context.Context, from, until time.Time, limit int, movieFallback bool, _ []frontend.RatingKey, selectTitles func([]frontend.Title) ([]frontend.Title, error), selectEntries func([]catalog.ScheduleEntry) ([]catalog.ScheduleEntry, error)) ([]catalog.ScheduleEntry, error) {
	return m.CalendarWindowSelected(ctx, from, until, limit, movieFallback, selectTitles, selectEntries)
}

func (velaCalendarMirror) CalendarTrendingKeys(context.Context) ([]frontend.RatingKey, error) {
	return nil, nil
}

func TestVelaCalendar(t *testing.T) {
	h := newPlaylistHarness(t, true)
	movie, other, hidden, show, _, _, episode, _, _ := h.seedCatalog()
	air := time.Date(2026, 12, 3, 1, 30, 0, 0, time.UTC)
	now := air.Add(time.Hour)
	h.titles[movie] = frontend.Title{Key: movie, Type: frontend.TypeMovie, Title: "Winter Lights", Released: air.Truncate(24 * time.Hour), Year: 2026}
	h.titles[episode] = frontend.Title{Key: episode, Type: frontend.TypeEpisode, Title: "A Clear Night", ShowTitle: "North Road", ShowKey: show, Season: 1, Episode: 2, Released: air}
	h.titles[other] = frontend.Title{Key: other, Type: frontend.TypeMovie, Title: "Summer Sky", Released: air.Add(2 * time.Hour)}
	h.titles[hidden] = frontend.Title{Key: hidden, Type: frontend.TypeMovie, Title: "Hidden", Released: air}
	ctx := context.Background()
	viewer := &frontend.Viewer{ID: 1}
	if err := h.state.Scrobble(ctx, viewer.ID, episode); err != nil {
		t.Fatal(err)
	}
	for _, key := range []frontend.RatingKey{show, movie} {
		if _, err := h.playlists.(*favorites.Playlists).Favorites.Set(ctx, viewer, favorites.Subject{Kind: favorites.KindTitle, ID: key.String()}, true); err != nil {
			t.Fatal(err)
		}
	}
	service := calendar.New(calendar.Options{Now: func() time.Time { return now }, Catalog: velaCalendarMirror{entries: []catalog.ScheduleEntry{
		{Title: h.titles[movie], Playable: true, ReleaseKind: "digital"},
		{Title: h.titles[hidden], Playable: true},
		{Title: h.titles[other], Playable: true},
		{Title: h.titles[episode], Playable: true},
	}}})
	settings := frontend.Settings{}
	h.inst.host.Config = func() frontend.Settings { return settings }
	h.inst.host.ReleaseCalendar = func(ctx context.Context, v *frontend.Viewer, q frontend.ReleaseCalendarQuery) ([]frontend.ReleaseEvent, error) {
		if v.ID != 1 || !q.Personal || q.Location.String() != "America/Toronto" {
			t.Fatalf("viewer=%v query=%+v", v, q)
		}
		return service.ViewerWindow(ctx, q, map[frontend.RatingKey]bool{show: true, movie: true, other: true, hidden: true},
			func() ([]frontend.RatingKey, error) {
				return h.state.CalendarInterests(ctx, v.ID, !q.ExcludeFavorites)
			},
			func([]frontend.Title) (map[frontend.RatingKey]bool, error) {
				return map[frontend.RatingKey]bool{episode: true, movie: true, other: true}, nil
			},
			func(keys []frontend.RatingKey) (map[frontend.RatingKey]bool, error) {
				return h.state.CalendarFollowed(ctx, v.ID, keys)
			},
			func(keys []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
				return h.state.PageUserData(ctx, v.ID, keys)
			})
	}
	const base = "/vela/v0/calendar?timezone=America/Toronto&start=2026-12-02"
	const path = base + "&end=2026-12-03"
	check := func(path string, want int) (*httptest.ResponseRecorder, map[string]any) {
		t.Helper()
		w, out := h.do("tok-1", http.MethodGet, path, "")
		if w.Code != want {
			t.Fatalf("%s: %d, want %d: %s", path, w.Code, want, w.Body.String())
		}
		return w, out
	}
	reasons := func(path string, want ...string) *httptest.ResponseRecorder {
		t.Helper()
		w, out := check(path, http.StatusOK)
		got := []string{}
		for _, event := range out["events"].([]any) {
			got = append(got, event.(map[string]any)["reason"].(string))
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: reasons %v, want %v: %s", path, got, want, w.Body.String())
		}
		return w
	}
	capability := func(want object) {
		t.Helper()
		_, caps := check("/vela/v0/capabilities", http.StatusOK)
		if got := caps["features"].(map[string]any)["calendar"]; !reflect.DeepEqual(got, want) {
			t.Fatalf("calendar capability: got %v, want %v", got, want)
		}
	}
	capability(object{"available": true})
	w := reasons(path, "watching", "pick", "favorite")
	if w.Header().Get("Cache-Control") != "private, max-age=0, must-revalidate" || w.Header().Get("ETag") == "" {
		t.Fatalf("calendar cache headers: %v", w.Header())
	}
	for _, phase := range []string{"db", "viewer", "query", "candidates", "interest", "hydrate", "visibility", "events", "cards", "encode", "total"} {
		if !strings.Contains(w.Result().Header.Get("Server-Timing"), phase+";dur=") {
			t.Fatalf("missing %s timing: %v", phase, w.Result().Header)
		}
	}
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Header.Set("Authorization", "Bearer tok-1")
	r.Header.Set("X-Vela-Device-Id", "dev-1")
	r.Header.Set("If-None-Match", w.Header().Get("ETag"))
	revalidated := httptest.NewRecorder()
	h.handler.ServeHTTP(revalidated, r)
	if revalidated.Code != http.StatusNotModified {
		t.Fatalf("revalidation: %d", revalidated.Code)
	}
	t.Logf("Sample response: %s", reasons(path+"&filter=mine", "watching", "favorite").Body.String())
	reasons(path+"&filter=picks", "pick")
	reasons(base+"&end=2027-01-12", "watching", "pick", "favorite")
	for _, invalid := range []string{
		base + "&end=2027-01-13", path + "&filter=trending",
		"/vela/v0/calendar?timezone=Nowhere&start=2026-12-02&end=2026-12-03",
		base + "&end=2026-02-30", base + "&end=2026-12-01",
	} {
		check(invalid, http.StatusBadRequest)
	}
	settings["offerFavorites"] = false
	reasons(path+"&filter=mine", "watching")
	reasons(path+"&filter=picks", "pick", "pick")
	settings["offerCalendar"] = false
	capability(object{"available": false, "reason": "disabled_by_owner"})
	check(path, http.StatusNotFound)
}
