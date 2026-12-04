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
)

type navigationExperience struct{ frontendtest.Experience }

func (navigationExperience) FilterFacets(_ context.Context, v *frontend.Viewer, _ frontend.Device, view, name string) ([]core.FacetValue, error) {
	if v.ID == 7 && view == "1" && name == "genre" {
		return []core.FacetValue{{Key: "Drama", Count: 2}, {Key: "Crime Drama", Count: 3}}, nil
	}
	return nil, nil
}

func TestCatalogClientQueryAndNavigation(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	alpha := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Alpha"}
	bravo := core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Bravo"}
	var browse frontend.ItemQuery
	exp := navigationExperience{frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", Type: core.TypeMovie}}, nil
		},
		LibraryItemsFunc: func(_ context.Context, v *frontend.Viewer, _ frontend.Device, view string, q frontend.ItemQuery) (core.Page, error) {
			if v.ID != 7 || view != "1" || !q.IndexedOnly || q.Sort != core.SortTitle || q.Filter.Group == nil {
				t.Fatalf("incorrect scope or query %+v", q)
			}
			switch q.Filter.FirstCharacter {
			case "A", "B":
				return core.Page{Total: 1, TotalExact: true}, nil
			case "":
				browse = q
				if q.After == alpha.Key || q.Filter.NameStartsWithOrGreater == "B" {
					return core.Page{Items: []core.Title{bravo}, Total: 2, TotalExact: true}, nil
				}
				return core.Page{Items: []core.Title{alpha, bravo}, Total: 2, TotalExact: true}, nil
			default:
				return core.Page{TotalExact: true}, nil
			}
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return nil, nil
		},
	}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity:   frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
		Experience: exp,
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/v2/catalog"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Profile-Id", "7")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	rules := `{"library_id":"1","match":"any","groups":[{"match":"all","rules":[{"field":"genre","op":"is","value":["Drama","Comedy"]},{"field":"year","op":"between","value":[1980,1989]}]}]`
	letters := call("POST", "/letters", rules+`}`)
	if letters.Code != 200 || !strings.Contains(letters.Body.String(), `"letter":"B","position":1`) {
		t.Fatalf("letters %d %s", letters.Code, letters.Body)
	}
	query := rules + `,"sort":"title","limit":1`
	first := call("POST", "/query", query+`}`)
	var envelope struct {
		Window string `json:"window_cursor"`
		Page   struct {
			Next string `json:"next_cursor"`
		}
	}
	if first.Code != 200 || json.Unmarshal(first.Body.Bytes(), &envelope) != nil || envelope.Window == "" || envelope.Page.Next == "" {
		t.Fatalf("page %d %s", first.Code, first.Body)
	}
	root := browse.Filter.Group
	if root.Operator != "or" || root.Children[0].Operator != "and" || root.Children[0].Children[0].Operator != "or" {
		t.Fatalf("boolean tree %+v", root)
	}
	second := call("POST", "/query", query+`,"cursor":"`+envelope.Page.Next+`"}`)
	if second.Code != 200 || browse.After != alpha.Key || !strings.Contains(second.Body.String(), `"title":"Bravo"`) {
		t.Fatalf("continuation %d %+v %s", second.Code, browse, second.Body)
	}
	seek := call("POST", "/query", query+`,"seek":1,"cursor":"`+envelope.Window+`"}`)
	if seek.Code != 200 || browse.Offset != 0 || browse.Filter.NameStartsWithOrGreater != "B" || !strings.Contains(seek.Body.String(), `"title":"Bravo"`) {
		t.Fatalf("seek %d %+v %s", seek.Code, browse, seek.Body)
	}
	changed := call("POST", "/query", strings.Replace(query, `"title"`, `"year"`, 1)+`,"cursor":"`+envelope.Page.Next+`"}`)
	if changed.Code != 400 || !strings.Contains(changed.Body.String(), "invalid_cursor") {
		t.Fatalf("accepted cursor from a different sort %d %s", changed.Code, changed.Body)
	}
	facets := call("GET", "/filters/search?library_id=1&facet=genre&q=dra", "")
	if facets.Code != 200 || !strings.Contains(facets.Body.String(), `"matches":["Drama"]`) || !strings.Contains(facets.Body.String(), `"count":3,"value":"Crime Drama"`) {
		t.Fatalf("facet search %d %s", facets.Code, facets.Body)
	}
}

func TestCalendarTimedAiringsSortByLocalDay(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
		ReleaseCalendar: func(context.Context, *frontend.Viewer, frontend.ReleaseCalendarQuery) ([]frontend.ReleaseEvent, error) {
			return []frontend.ReleaseEvent{
				{Key: core.MovieKey(1), Type: "movie", Title: "Date only", Date: "2026-11-07"},
				{Key: core.EpisodeKey(2, 1, 1), Type: "episode", Title: "Timed", Date: "2026-11-08",
					AirAt: time.Date(2026, 11, 8, 2, 0, 0, 0, time.UTC), AirTime: "02:00", AirTimezone: "UTC"},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/v2/calendar?start=2026-11-07&end=2026-11-07&timezone=America%2FToronto", nil)
	r.Header.Set("Authorization", "Bearer grant")
	r.Header.Set("X-Profile-Id", "7")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, `"air_date":"2026-11-08","air_time":"02:00","air_timezone":"UTC"`) ||
		strings.Index(body, `"title":"Timed"`) >= strings.Index(body, `"title":"Date only"`) || strings.Contains(body, `"local_air_date":"2026-11-08"`) {
		t.Fatalf("timed calendar %d %s", w.Code, body)
	}
}
