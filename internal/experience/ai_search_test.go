package experience

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type describeSource struct {
	fakeVibe
	enabled bool
	waits   []bool
}

func (s *describeSource) DescriptiveSearchAvailable() bool { return s.enabled }
func (s *describeSource) DescribeSearch(_ context.Context, _ *core.User, _ string, wait bool) (core.DescriptiveResult, error) {
	s.waits = append(s.waits, wait)
	return core.DescriptiveResult{State: "ready", Items: s.items}, nil
}

func TestAISearchPolicyAndAvailability(t *testing.T) {
	viewer := &core.User{ID: 7, MaxContentRating: "PG"}
	source := &describeSource{enabled: true, fakeVibe: fakeVibe{items: []core.Title{
		{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Family pick", ContentRating: "PG"},
		{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Adult", Adult: true},
		{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "Too mature", ContentRating: "R"},
		{Key: core.MovieKey(4), Type: core.TypeMovie, Title: "Unavailable", ContentRating: "PG"},
	}}}
	s := &Service{d: ServiceDeps{Active: func(context.Context, int64) (*core.User, error) { return viewer, nil }, Libraries: []Library{{ID: 1, Type: core.TypeMovie}}, Search: Search{Vibe: VibeSearch{Source: source}}, Visibility: Visibility{SectionFor: func(core.MediaType) (int, bool) { return 1, true }, FilterAvailable: func(_ context.Context, titles []core.Title) []core.Title {
		var out []core.Title
		for _, title := range titles {
			if title.Key != core.MovieKey(4) {
				out = append(out, title)
			}
		}
		return out
	}}}}
	if !s.AISearchAvailable() || !s.DescriptiveSearchAvailable() {
		t.Fatal("enabled AI unavailable")
	}
	for _, wait := range []bool{false, true} {
		var got frontend.SearchPage
		var err error
		if wait {
			got, err = s.AISearch(context.Background(), viewer, core.Device{}, "a night in", frontend.ItemQuery{Limit: 50})
		} else {
			got, err = s.DescriptiveSearch(context.Background(), viewer, core.Device{}, "a night in", frontend.ItemQuery{Limit: 50})
		}
		if err != nil || len(got.Page.Items) != 1 || got.Page.Items[0].Key != core.MovieKey(1) {
			t.Fatalf("wait %v: %+v %v", wait, got, err)
		}
	}
	if len(source.waits) != 2 || source.waits[0] || !source.waits[1] {
		t.Fatalf("wait lanes %v", source.waits)
	}
	viewer.AllowedLibraries = []core.LibraryID{2}
	page, err := s.AISearch(context.Background(), viewer, core.Device{}, "a night in", frontend.ItemQuery{})
	if err != nil || len(page.Page.Items) != 0 {
		t.Fatalf("changed library policy: %+v %v", page, err)
	}
	source.enabled = false
	if s.AISearchAvailable() || s.DescriptiveSearchAvailable() {
		t.Fatal("advertised after AI disabled")
	}
	if _, err = s.AISearch(context.Background(), viewer, core.Device{}, "a night in", frontend.ItemQuery{}); err == nil {
		t.Fatal("disabled AI was called")
	}
}

func TestTypeAheadDescriptionRespectsLibraryMembership(t *testing.T) {
	viewer := &core.User{ID: 7, IsOwner: true}
	in := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Inside"}
	out := core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Outside"}
	source := &describeSource{enabled: true, fakeVibe: fakeVibe{items: []core.Title{out, in}}}
	s := &Service{d: ServiceDeps{
		Active: func(context.Context, int64) (*core.User, error) { return viewer, nil },
		PluginLibraries: &fakePluginLibraries{libs: []core.Library{
			{ID: core.LibraryMovies, Source: core.LibraryBuiltin, MediaType: core.TypeMovie},
			{ID: 12, Source: core.LibraryCollection, CollectionID: 42, MediaType: core.TypeMovie},
		}},
		Visibility: Visibility{SectionFor: func(core.MediaType) (int, bool) { return int(core.LibraryMovies), true }},
		PageExclusions: func(context.Context, *core.User, core.MediaType) LibraryPageExclusions {
			return LibraryPageExclusions{}
		},
		Browse: func(_ context.Context, q core.BrowseQuery) (core.Page, error) {
			if q.Filter.Query != "" {
				return core.Page{}, nil // The query describes the film without naming it.
			}
			if q.Filter.CollectionMembers != 42 || len(q.Filter.IncludeKeys) != 2 {
				t.Fatalf("unexpected membership probe: %+v", q)
			}
			return core.Page{Items: []core.Title{in}, Total: 1}, nil
		},
		Search: Search{Vibe: VibeSearch{Source: source}},
	}}
	query := "a night in the city"
	q := frontend.ItemQuery{SearchView: "12", SearchSupplements: true}
	page, err := s.SearchTypeAhead(t.Context(), viewer, core.Device{}, query, q)
	if err != nil || len(page.Sources) != 1 || page.Sources[0].ID != "description" {
		t.Fatalf("type-ahead sources = %+v, %v", page.Sources, err)
	}
	items, err := page.Sources[0].Read(t.Context())
	if err != nil || len(items) != 1 || items[0].Key != in.Key {
		t.Fatalf("scoped description items = %+v, %v", items, err)
	}
	pageAll, err := s.AISearch(t.Context(), viewer, core.Device{}, query, frontend.ItemQuery{})
	if err != nil || len(pageAll.Page.Items) != 2 || pageAll.Page.Items[0].Key != out.Key {
		t.Fatalf("global description items = %+v, %v", pageAll.Page.Items, err)
	}
}
