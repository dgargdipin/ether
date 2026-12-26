package plex

import (
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestCollectionTitleSearchGrammar(t *testing.T) {
	cs := []core.Collection{{Title: "Archive Bright-Stars"}, {Title: "Archive Café"}, {Title: "Quiet (Moon)"}}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"title=bright", []string{"Archive Bright-Stars"}},
		{"title=Stars", nil},
		{"title=right", nil},
		{"title=archive%20bright", []string{"Archive Bright-Stars"}},
		{"title=archive%20%20bright", nil},
		{"title=cafe", []string{"Archive Café"}},
		{"title!=CAFE", []string{"Archive Bright-Stars", "Archive Café", "Quiet (Moon)"}},
		{"title!=stars", []string{"Archive Café", "Quiet (Moon)"}},
		{"title%3C=quiet", []string{"Quiet (Moon)"}},
		{"title%3E=stars", []string{"Archive Bright-Stars"}},
		{"title==Archive", nil},
		{"title=absent,quiet", []string{"Quiet (Moon)"}},
		{"title=Moon", nil},
		{"title=%28moon", []string{"Quiet (Moon)"}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			q, err := url.ParseQuery(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, c := range filterCollectionTitles(cs, q) {
				got = append(got, c.Title)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestCollectionTitleFilterBeforePaging(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	for i, name := range []string{"Archive North", "Archive South", "Quiet Shore"} {
		key := core.SmartKey(int64(881 + i))
		f.cols.cols[key] = core.Collection{Key: key, Title: name, Kind: "user", Type: core.TypeMovie}
	}
	rec := f.get(t, "/library/sections/1/all?type=18&title=quiet&X-Plex-Container-Start=0&X-Plex-Container-Size=1", jsonAccept...)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	mc := decodeJSON(t, rec)
	if mc["totalSize"] != float64(1) || mc["size"] != float64(1) {
		t.Fatalf("filtered page: %v", mc)
	}
	if rec.Header().Get("X-Plex-Container-Total-Size") != "1" {
		t.Fatalf("total header: %v", rec.Header())
	}
}

func TestAllSectionsCollectionPages(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.cols.cols[core.CollectionKey(8092)] = core.Collection{Key: core.CollectionKey(8092), Title: "Second Collection", Kind: "franchise", Type: core.TypeMovie}
	rec := f.get(t, "/library/collections?X-Plex-Container-Start=1&X-Plex-Container-Size=1", jsonAccept...)
	mc := decodeJSON(t, rec)
	rows, _ := mc["Metadata"].([]any)
	if mc["offset"] != float64(1) || mc["totalSize"] != float64(2) || len(rows) != 1 ||
		rows[0].(map[string]any)["title"] != "Second Collection" {
		t.Fatalf("second page: %s", rec.Body.String())
	}
}

func TestGlobalCollectionKeys(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d_movie_sections", n), func(t *testing.T) {
			f := newFixture(func(d *testServerDeps) {
				d.Deps.Sections = []Section{
					{ID: 1, Type: core.TypeMovie, Title: "Movies"},
					{ID: 3, Type: core.TypeMovie, Title: "Other movies", LibraryID: 3},
				}[:n]
			})
			defer f.srv.Close()
			rec := f.get(t, "/library/collections", jsonAccept...)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /library/collections returned %d: %s", rec.Code, rec.Body.String())
			}
			mc := decodeJSON(t, rec)
			rows, _ := mc["Metadata"].([]any)
			var keys []any
			for _, row := range rows {
				keys = append(keys, row.(map[string]any)["ratingKey"])
			}
			want := core.CollectionKey(8091).String()
			if len(keys) != 1 || keys[0] != want || mc["totalSize"] != float64(1) {
				t.Fatalf("ratingKeys=%v totalSize=%v, want [%s] and totalSize=1", keys, mc["totalSize"], want)
			}
		})
	}
}
