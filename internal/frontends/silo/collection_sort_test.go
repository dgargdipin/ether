package silo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func TestSortCollectionTitles(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2025, 1, d, 0, 0, 0, 0, time.UTC) }
	titles := []frontend.Title{
		{Title: "Old film", Type: frontend.TypeMovie, Released: day(1)},
		{Title: "New show", Type: frontend.TypeShow, Released: day(9)},
		{Title: "New film", Type: frontend.TypeMovie, Released: day(5)},
		{Title: "Old show", Type: frontend.TypeShow, Released: day(2)},
	}
	names := func(ts []frontend.Title) []string {
		var out []string
		for _, t := range ts {
			out = append(out, t.Title)
		}
		return out
	}
	got, err := sortCollectionTitles(slices.Clone(titles), "-release_date", "")
	if err != nil || !slices.Equal(names(got), []string{"New show", "New film", "Old show", "Old film"}) {
		t.Fatalf("newest first = %v, %v", names(got), err)
	}
	got, err = sortCollectionTitles(slices.Clone(titles), "release_date", "asc")
	if err != nil || !slices.Equal(names(got), []string{"Old film", "Old show", "New film", "New show"}) {
		t.Fatalf("oldest first = %v, %v", names(got), err)
	}
	got, err = sortCollectionTitles(slices.Clone(titles), "", "")
	if err != nil || !slices.Equal(names(got), names(titles)) {
		t.Fatalf("no sort keeps the collection order: %v, %v", names(got), err)
	}
	if _, err := sortCollectionTitles(slices.Clone(titles), "popularity", ""); err == nil {
		t.Fatal("an unknown sort must be refused")
	}
}

// longCollection holds 6,000 movies followed by one series, the newest title.
type longCollection struct {
	frontendtest.Experience
	stalls bool
}

const longCollectionMovies = 6000

func (e longCollection) PersonalCollectionList(context.Context, *frontend.Viewer, int) ([]frontend.Collection, bool, error) {
	return nil, false, nil
}

func (e longCollection) CollectionRead(_ context.Context, _ *frontend.Viewer, key frontend.RatingKey, personal bool) (frontend.Collection, error) {
	if personal {
		return frontend.Collection{}, frontend.ErrNotFound
	}
	return frontend.Collection{Key: key, Title: "Long", ChildCount: longCollectionMovies + 1}, nil
}

func (e longCollection) CollectionReadItems(ctx context.Context, v *frontend.Viewer, key frontend.RatingKey, personal bool, _ int64, offset, limit int) (frontend.CollectionCardPage, error) {
	c, err := e.CollectionRead(ctx, v, key, personal)
	if err != nil {
		return frontend.CollectionCardPage{}, err
	}
	page := frontend.CollectionCardPage{Collection: c, Revision: "r1"}
	if e.stalls && offset > 0 {
		page.More = true
		return page, nil
	}
	end := min(offset+limit, longCollectionMovies+1)
	for n := offset; n < end; n++ {
		title := frontend.Title{Key: core.MovieKey(int64(n + 1)), Type: core.TypeMovie, Title: "Movie", Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}
		if n == longCollectionMovies {
			title = frontend.Title{Key: core.ShowKey(91759), Type: core.TypeShow, Title: "Last series", Released: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)}
		}
		page.Titles = append(page.Titles, title)
	}
	page.Consumed, page.Next, page.More = end-offset, int64(end), end <= longCollectionMovies
	return page, nil
}

func TestCollectionSortAndFilterReadToTheEnd(t *testing.T) {
	call := func(exp longCollection, query string) *httptest.ResponseRecorder {
		inst, err := (Frontend{MachineID: "collection-test"}).Mount(context.Background(), frontend.Host{
			Identity:   frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 7}, nil }},
			Experience: exp,
		})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodGet, "/api/v2/catalog?source=library_collection&limit=2&collection_id="+ids.RatingKeyGUID(core.SmartKey(42))+query, nil)
		r.Header.Set("Authorization", "Bearer viewer")
		r.Header.Set("X-Profile-Id", "7")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	type page struct {
		Total int  `json:"total"`
		Exact bool `json:"total_exact"`
		Items []struct {
			Title string `json:"title"`
		} `json:"items"`
	}
	for _, tt := range []struct {
		query string
		total int
	}{
		{"&type=series", 1},
		{"&sort=release_date&order=desc", longCollectionMovies + 1},
	} {
		w := call(longCollection{}, tt.query)
		var got page
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
			t.Fatalf("%s: %d %s", tt.query, w.Code, w.Body.String())
		}
		if got.Total != tt.total || !got.Exact || len(got.Items) == 0 || got.Items[0].Title != "Last series" {
			t.Errorf("%s: %+v", tt.query, got)
		}
	}
	// A read that stops short must not answer with an exact total.
	if w := call(longCollection{stalls: true}, "&type=series"); w.Code == 200 {
		t.Fatalf("a partial read answered 200: %s", w.Body.String())
	}
}
