package vela

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type typeAheadFake struct {
	frontendtest.Experience
	titles  map[frontend.RatingKey]frontend.Title
	offered int
}

func (f *typeAheadFake) SearchTypeAhead(_ context.Context, _ *frontend.Viewer, _ frontend.Device, query string, q frontend.ItemQuery) (frontend.TypeAheadPage, error) {
	if query == "Spider-Man" || query == "Lil Wayne" {
		t := f.titles[1]
		t.Title = query
		return frontend.TypeAheadPage{
			Exact: true, Confident: true, Ranked: []frontend.RatingKey{1},
			SearchPage: frontend.SearchPage{Page: frontend.Page{Items: []frontend.Title{t}}},
		}, nil
	}
	if query == "Dalimb" {
		if q.SearchSupplements {
			t := f.titles[15]
			t.Title = query
			return frontend.TypeAheadPage{
				Exact: true, Confident: true, Ranked: []frontend.RatingKey{t.Key},
				SearchPage: frontend.SearchPage{Page: frontend.Page{Items: []frontend.Title{t}}},
			}, nil
		}
		return frontend.TypeAheadPage{}, nil
	}
	out := frontend.TypeAheadPage{}
	for k := frontend.RatingKey(1); k <= 14; k++ {
		out.Ranked = append(out.Ranked, k)
		if int(k) <= q.Limit {
			out.Page.Items = append(out.Page.Items, f.titles[k])
		}
	}
	if q.SearchSupplements {
		f.offered++
		out.Sources = []frontend.TypeAheadSource{{
			ID: "test-description", Kind: "description", Label: "Matches your description", Lead: true,
			Read: func(context.Context) ([]frontend.Title, error) { return []frontend.Title{f.titles[15]}, nil },
		}}
	}
	return out, nil
}

func (f *typeAheadFake) AISearchVisible(_ context.Context, _ *frontend.Viewer, keys []frontend.RatingKey) ([]frontend.Title, error) {
	var out []frontend.Title
	for _, k := range keys {
		if title, ok := f.titles[k]; ok {
			out = append(out, title)
		}
	}
	return out, nil
}

func TestTypeAheadSearchCursorAndSourceDelivery(t *testing.T) {
	source := &typeAheadFake{titles: make(map[frontend.RatingKey]frontend.Title)}
	for n := 1; n <= 15; n++ {
		key := frontend.RatingKey(n)
		source.titles[key] = frontend.Title{Key: key, Type: frontend.TypeMovie, Title: fmt.Sprintf("Card %d", n), Summary: "hidden on the card", Runtime: 80 * time.Minute}
	}
	i := &instance{ctx: t.Context(), host: frontend.Host{Identity: identityFake{}, Experience: source}}
	request := func(method, path, device string, body object, handler http.HandlerFunc) (*httptest.ResponseRecorder, object) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, path, nil)
		r = r.WithContext(context.WithValue(t.Context(), bodyKey{}, json.RawMessage(raw)))
		r.Header.Set("Authorization", "Bearer test")
		r.Header.Set("X-Vela-Device-Id", device)
		r.Header.Set("X-Vela-Diagnostics", "1")
		r.Header.Set("Origin", "https://vela.example")
		w := httptest.NewRecorder()
		handler(w, r)
		var page object
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode %d %s: %v", w.Code, w.Body.String(), err)
		}
		return w, page
	}
	post := func(query, intent, cursor string, generation int) (*httptest.ResponseRecorder, object) {
		return request("POST", "/vela/v0/search", "typeahead-device", object{
			"mode": "typeahead", "query": query, "intent": intent, "cursor": cursor,
			"generation": generation, "idempotencyKey": fmt.Sprintf("%d-%s", generation, intent),
		}, i.search)
	}
	for n, q := range []string{"Spider-Man", "Lil Wayne"} {
		w, out := post(q, "submitted", "", n+1)
		if w.Code != 200 || out["match"] != "title" || out["updates"] != nil || out["state"] != nil {
			t.Fatalf("exact title response: %d %v", w.Code, out)
		}
	}
	q := "cozy rainy day comedies"
	w, first := post(q, "typing", "", 3)
	if w.Code != 200 || first["match"] != "weak" || len(first["items"].([]any)) != 12 || first["updates"] != nil || source.offered != 0 {
		t.Fatalf("typing response: %d %v", w.Code, first)
	}
	if !strings.Contains(w.Header().Get("Server-Timing"), "local;dur=") || w.Header().Get("Timing-Allow-Origin") != "https://vela.example" {
		t.Fatalf("missing diagnostic timing: %v", w.Header())
	}
	card := first["items"].([]any)[0].(map[string]any)
	if card["summary"] != nil || card["genres"] != nil || card["durationSeconds"] != float64(4800) {
		t.Fatalf("unexpected compact card %+v", card)
	}
	cursor := first["nextCursor"].(string)
	w, submitted := post(q, "submitted", "", 3)
	if w.Code != 200 || submitted["nextCursor"] != cursor || source.offered != 1 {
		t.Fatalf("submitted response: %d %v", w.Code, submitted)
	}
	update := submitted["updates"].(map[string]any)
	handle := update["handle"].(string)
	if update["sources"].([]any)[0].(map[string]any)["placement"] != "lead" {
		t.Fatalf("missing lead placement: %v", update)
	}
	w, second := post(q, "submitted", cursor, 3)
	if w.Code != 200 || len(second["items"].([]any)) != 2 || second["items"].([]any)[0].(map[string]any)["name"] != "Card 13" {
		t.Fatalf("cursor response: %d %v", w.Code, second)
	}
	path := "/vela/v0/search/updates?handle=" + handle
	w, _ = request("GET", path, "another-device", nil, i.typeAheadUpdates)
	if w.Code != 404 {
		t.Fatalf("wrong device polled handle: %d", w.Code)
	}
	w, updates := request("GET", path, "typeahead-device", nil, i.typeAheadUpdates)
	if w.Code != 200 || updates["terminal"] != true || len(updates["batches"].([]any)) != 1 {
		t.Fatalf("update response: %d %v", w.Code, updates)
	}
	batch := updates["batches"].([]any)[0].(map[string]any)
	if batch["items"].([]any)[0].(map[string]any)["name"] != "Card 15" {
		t.Fatalf("wrong supplemental result: %v", batch)
	}
	w, repeated := request("GET", path, "typeahead-device", nil, i.typeAheadUpdates)
	if w.Code != 200 || repeated["batches"].([]any)[0].(map[string]any)["deliveryId"] != batch["deliveryId"] {
		t.Fatalf("retry changed delivery id: %d %v", w.Code, repeated)
	}
	w, _ = post("Next query", "typing", "", 4)
	if w.Code != 200 {
		t.Fatalf("next generation response: %d", w.Code)
	}
	w, typing := post("Dalimb", "typing", "", 5)
	if w.Code != 200 || len(typing["items"].([]any)) != 0 {
		t.Fatalf("cold typing response: %d %v", w.Code, typing)
	}
	w, cold := post("Dalimb", "submitted", "", 5)
	if w.Code != 200 || cold["match"] != "title" || len(cold["items"].([]any)) != 1 || cold["items"].([]any)[0].(map[string]any)["name"] != "Dalimb" {
		t.Fatalf("cold submitted response: %d %v", w.Code, cold)
	}
	w, expired := post(q, "submitted", cursor, 3)
	if w.Code != 409 || expired["error"].(map[string]any)["code"] != "cursor_expired" {
		t.Fatalf("stale cursor response: %d %v", w.Code, expired)
	}
}
