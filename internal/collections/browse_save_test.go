package collections

import (
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSavedBrowseFilterMembership(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) }
	cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(now))
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	svc, err := New(db, cat, nil, WithNow(now))
	if err != nil {
		t.Fatal(err)
	}

	fixtures := []struct {
		title, original, alternate, genre string
		year                              int
	}{
		{"West Wind", "", "", "Drama", 2001},
		{"City Lights", "West Side", "", "Comedy", 2001},
		{"Mountain Town", "", "Wild West", "Drama", 2002},
		{"Road Home", "", "", "Drama", 2001},
		{"West Shore", "", "", "Action", 2001},
	}
	for i, row := range fixtures {
		id := int64(i + 1)
		title := core.Title{
			Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id},
			Title: row.title, OriginalTitle: row.original, Genres: []string{row.genre},
			Released: time.Date(row.year, 1, 1, 0, 0, 0, 0, time.UTC), Year: row.year,
		}
		if row.alternate != "" {
			title.AlternativeTitles = []string{row.alternate}
		}
		if err := cat.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}

	leaf := func(filter core.Filter) core.FilterGroup {
		return core.FilterGroup{Operator: "and", Filter: &filter}
	}
	alternatives := core.FilterGroup{
		Operator: "or",
		Children: []core.FilterGroup{
			leaf(core.Filter{Genres: []string{"Drama"}}),
			leaf(core.Filter{Genres: []string{"Comedy"}}),
		},
	}
	for _, tc := range []struct {
		name  string
		terms []core.FilterGroup
		rules []core.CollectionRule
		want  []core.RatingKey
	}{
		{
			"Title search",
			[]core.FilterGroup{leaf(core.Filter{Query: "West"})},
			[]core.CollectionRule{cr("titleText", "is", "West")},
			[]core.RatingKey{core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(5)},
		},
		{
			"Grouped genres and year",
			[]core.FilterGroup{alternatives, leaf(core.Filter{YearFrom: 2001, YearTo: 2001})},
			[]core.CollectionRule{cr("genre", "in", []string{"Drama", "Comedy"}), cr("year", "is", 2001)},
			[]core.RatingKey{core.MovieKey(1), core.MovieKey(2), core.MovieKey(4)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, err := cat.Browse(ctx, core.BrowseQuery{Filter: core.Filter{
				Type: core.TypeMovie, LocalOnly: true,
				Group: &core.FilterGroup{Operator: "and", Children: tc.terms},
			}, Limit: 20})
			if err != nil {
				t.Fatal(err)
			}
			spec, err := svc.CreateSpec(ctx, core.CollectionSpec{
				Name: tc.name, MediaType: MediaMovie, LocalOnly: true, Match: MatchAll,
				Sources: []core.CollectionSource{{Kind: "catalog"}}, Rules: tc.rules,
			})
			if err != nil {
				t.Fatal(err)
			}
			saved, _, err := svc.SavedBuild(ctx, spec.ID)
			if err != nil {
				t.Fatal(err)
			}
			keys := func(titles []core.Title) []core.RatingKey {
				out := make([]core.RatingKey, len(titles))
				for i, title := range titles {
					out[i] = title.Key
				}
				slices.Sort(out)
				return out
			}
			before, after := keys(page.Items), keys(saved)
			if !slices.Equal(before, tc.want) || !slices.Equal(before, after) {
				t.Fatalf("browse %v, saved %v, want %v", before, after, tc.want)
			}
		})
	}
}
