package experience

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type pagingLibraries struct {
	fakePluginLibraries
	calls   int
	windows []int
}

// Search answers the same equal-scored titles in a different order on every
// call, as an upstream with ties does.
func (p *pagingLibraries) Search(_ context.Context, _ core.Library, _ string, _ frontend.ItemQuery, window int) ([]core.Title, error) {
	p.calls++
	p.windows = append(p.windows, window)
	out := make([]core.Title, 0, 300)
	for i := 0; i < 300; i++ {
		seq := int64(i + 1)
		if p.calls%2 == 0 {
			seq = int64(300 - i)
		}
		out = append(out, core.Title{Key: core.PluginKey(seq), Title: "Love", LibraryID: 9, SearchScore: 0.5})
	}
	return out, nil
}

// A library search pages through one ranking: every page is new titles.
func TestPluginLibrarySearchPagesAreStable(t *testing.T) {
	ctx := context.Background()
	viewer := &core.User{ID: 8, AllowedLibraries: []core.LibraryID{9}}
	libs := &pagingLibraries{}
	svc := &Service{d: ServiceDeps{Active: func(context.Context, int64) (*core.User, error) { return viewer, nil }, PluginLibraries: libs}}
	lib := core.Library{ID: 9, Source: core.LibraryPlugin}
	seen := map[core.RatingKey]bool{}
	for page := 0; page < 5; page++ {
		q := frontend.ItemQuery{Limit: 50, Offset: page * 50}
		q.Filter.Query = "love"
		res, err := svc.readPluginLibraryItems(ctx, viewer, lib, q)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range res.Items {
			if seen[it.Key] {
				t.Fatalf("page %d repeats %v", page+1, it.Key)
			}
			seen[it.Key] = true
		}
	}
	if len(seen) != 250 {
		t.Fatalf("5 pages of 50 gave %d titles", len(seen))
	}
	for _, w := range libs.windows {
		if w != libs.windows[0] {
			t.Fatalf("the candidate window changed between pages: %v", libs.windows)
		}
	}
}

// tiedLibrary orders equal titles its own way, not by key, and gives no more
// than it is asked for.
type tiedLibrary struct{ fakePluginLibraries }

func (*tiedLibrary) PluginInGlobalSearch(context.Context, string) bool { return true }

func (*tiedLibrary) Search(_ context.Context, _ core.Library, _ string, _ frontend.ItemQuery, window int) ([]core.Title, error) {
	var out []core.Title
	for i := range min(window, 150) {
		out = append(out, core.Title{Key: core.PluginKey(int64(1 + i*7%150)), Type: core.TypeMovie, Title: "Love", LibraryID: 9, SearchScore: 1})
	}
	return out, nil
}

// Until the stored search is ready each page ranks the libraries' hits again.
// Equal titles must not move from one page to another.
func TestSearchAcrossLibrariesPagesAreStable(t *testing.T) {
	viewer := &core.User{ID: 8, AllowedLibraries: []core.LibraryID{9}}
	libs := &tiedLibrary{fakePluginLibraries{libs: []core.Library{{ID: 9, Source: core.LibraryPlugin, PluginID: "songs"}}}}
	svc := &Service{d: ServiceDeps{Active: func(context.Context, int64) (*core.User, error) { return viewer, nil }, PluginLibraries: libs,
		LibraryPresentation: func(_ core.Presentations, mt core.MediaType) (core.MediaType, string, bool) { return mt, "", true }}}
	seen := map[core.RatingKey]bool{}
	for offset := 0; offset < 150; offset += 40 {
		page, _, err := svc.search(t.Context(), viewer, core.Device{}, "love", frontend.ItemQuery{Limit: 40, Offset: offset, NoTotal: true}, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range page.Page.Items {
			seen[item.Key] = true
		}
	}
	if len(seen) != 150 {
		t.Fatalf("the pages have %d different titles, want 150", len(seen))
	}
}

// Until the stored search is ready each page ranks the catalogue's candidates
// again, and a title with the searched name leads. A page that reads more of
// them than the page before, even one more, moves titles between the pages.
func TestSearchPagesAreStableBeforeTheStoredSearchIsReady(t *testing.T) {
	const films = 2400
	catalogue := make([]core.Title, 0, films)
	for i := range films {
		film := core.Title{Key: core.MovieKey(int64(1 + i)), Type: core.TypeMovie, Title: fmt.Sprint("The Tall Stranger ", i), SearchScore: 1 - float64(i)/(2*films)}
		if i%37 == 0 || i == 1000 {
			film.Title = "Stranger"
		}
		if i%12 == 0 {
			film.Rating = 8
		}
		catalogue = append(catalogue, film)
	}
	viewer := &core.User{ID: 8, IsOwner: true}
	visibility := Visibility{SectionFor: func(core.MediaType) (int, bool) { return 1, true }}
	svc := &Service{d: ServiceDeps{
		Visibility: visibility,
		Active:     func(context.Context, int64) (*core.User, error) { return viewer, nil },
		Libraries:  []Library{{ID: 1, Type: core.TypeMovie}},
		Search: Search{Visibility: visibility, Catalog: func(_ context.Context, _ string, _ []core.MediaType, limit int) ([]core.Title, error) {
			return slices.Clone(catalogue[:min(limit, films)]), nil
		}},
	}}
	// The second search keeps every twelfth film. What is left of the 1,000
	// does not fill its second page.
	for minRating, want := range map[float64]int{0: 1000, 5: 83} {
		seen, titles := map[core.RatingKey]bool{}, 0
		for offset, more := 0, true; more; offset += 50 {
			page, _, err := svc.search(t.Context(), viewer, core.Device{}, "stranger", frontend.ItemQuery{Limit: 50, Offset: offset, NoTotal: true, Filter: core.Filter{MinRating: minRating}}, true)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range page.Page.Items {
				seen[item.Key] = true
				titles++
			}
			more = page.Continuation == frontend.ContinuationMore
		}
		if titles != want || len(seen) != want {
			t.Errorf("rating %v: the pages have %d titles, %d of them different, want %d", minRating, titles, len(seen), want)
		}
	}
}
