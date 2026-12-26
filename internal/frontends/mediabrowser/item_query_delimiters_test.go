package mediabrowser

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestItemQueryListDelimiters(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query url.Values
		want  frontend.Filter
	}{
		{
			name: "Jellyfin pipe-delimited text filters",
			query: url.Values{
				"Genres":          {"Drama|Horror"},
				"Tags":            {"Family, friends|Festival"},
				"Studios":         {"Studio, Inc.|Another Studio"},
				"OfficialRatings": {"PG|PG-13"},
			},
			want: frontend.Filter{
				Genres:         []string{"Drama", "Horror"},
				TagNames:       []string{"Family, friends", "Festival"},
				Studios:        []string{"Studio, Inc.", "Another Studio"},
				ContentRatings: []string{"PG", "PG-13"},
			},
		},
		{
			name: "repeated values preserve literal commas",
			query: url.Values{
				"Genres":          {"Drama, historical", "Horror"},
				"Tags":            {"A, B", "C"},
				"Studios":         {"Studio, Inc.", "Another Studio"},
				"OfficialRatings": {"PG", "PG-13"},
			},
			want: frontend.Filter{
				Genres:         []string{"Drama, historical", "Horror"},
				TagNames:       []string{"A, B", "C"},
				Studios:        []string{"Studio, Inc.", "Another Studio"},
				ContentRatings: []string{"PG", "PG-13"},
			},
		},
		{
			name: "single text values preserve literal commas",
			query: url.Values{
				"Genres":          {"Sci-Fi, Fantasy"},
				"Tags":            {"Family, friends"},
				"Studios":         {"Warner Bros., Inc."},
				"OfficialRatings": {"PG,PG-13"},
				"Years":           {"1995,1998"},
			},
			want: frontend.Filter{
				Genres:         []string{"Sci-Fi, Fantasy"},
				TagNames:       []string{"Family, friends"},
				Studio:         "Warner Bros., Inc.",
				ContentRatings: []string{"PG,PG-13"},
				Years:          []int{1995, 1998},
			},
		},
		{
			name: "comma-delimited arrays and a scalar search",
			query: url.Values{
				"Years":      {"1996", "1995"},
				"SearchTerm": {"A, B | C"},
			},
			want: frontend.Filter{YearFrom: 1995, YearTo: 1996, Query: "A, B | C"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/Items?"+tc.query.Encode(), nil)
			if got := itemQuery(r).Filter; !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Items filter = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestItemFacetFilterListDelimiters(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query url.Values
		want  frontend.Filter
	}{
		{"comma-separated StudioIds", url.Values{"StudioIds": {"studio-a,studio-b"}}, frontend.Filter{Studios: []string{"studio-a", "studio-b"}}},
		{"repeated StudioIds", url.Values{"StudioIds": {"studio-a", "studio-b"}}, frontend.Filter{Studios: []string{"studio-a", "studio-b"}}},
		{"comma-separated GenreIds", url.Values{"GenreIds": {"drama,horror"}}, frontend.Filter{Genres: []string{"drama", "horror"}}},
		{"comma-separated PersonIds", url.Values{"PersonIds": {"123,123"}}, frontend.Filter{Person: 123}},
		{"repeated PersonIds", url.Values{"PersonIds": {"123", "123"}}, frontend.Filter{Person: 123}},
		{"studio names take precedence", url.Values{"StudioIds": {"studio-a"}, "Studios": {"Named Studio"}}, frontend.Filter{Studio: "Named Studio"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/Items?"+tc.query.Encode(), nil)
			q := itemQuery(r)
			err := (&instance{}).resolveItemFacetFilters(r, &q, false, func(_, id string) (frontend.FacetValue, error) {
				return frontend.FacetValue{Key: id}, nil
			})
			if err != nil || !reflect.DeepEqual(q.Filter, tc.want) {
				t.Fatalf("Items filter = %+v, err %v, want %+v", q.Filter, err, tc.want)
			}
		})
	}
}
