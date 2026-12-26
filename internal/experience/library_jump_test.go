package experience

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// LibraryJumpCounts may only read the catalogue's first-character tally,
// under the indexed, local-only read context; every library or viewer whose
// count would read members or titles answers not ok without a catalogue read.
func TestLibraryJumpCountsReadOnlyTheTally(t *testing.T) {
	rule := core.LibraryExclusion{MediaType: "movie", Match: "all", Rules: []core.CollectionRule{{Field: "genre", Op: "is", Value: json.RawMessage(`"Horror"`)}}}
	libs := []core.Library{
		{ID: core.LibraryMovies, Source: core.LibraryBuiltin, MediaType: core.TypeMovie},
		{ID: core.LibraryShows, Source: core.LibraryBuiltin, MediaType: core.TypeShow, Rules: []core.LibraryExclusion{{MediaType: "show", Match: "all", Rules: rule.Rules, Scope: core.VisibilityLibrary}}},
		{ID: 20, Source: core.LibraryCatalog, MediaType: core.TypeMovie},
		{ID: 21, Source: core.LibraryCatalog, MediaType: core.TypeMovie, Rules: []core.LibraryExclusion{rule}},
		{ID: 22, Source: core.LibraryCatalog, MediaType: core.TypeMovie, VisibilityDefault: "hide"},
		{ID: 23, Source: core.LibraryCatalog, MediaType: core.TypeMovie, Sources: []string{core.ArrCatalogueSourcePrefix + "radarr"}},
		{ID: 24, Source: core.LibraryCatalog, MediaType: core.TypeMovie, Sources: []string{"list:imdb:ls1"}},
		{ID: 25, Source: core.LibraryCatalog, Sources: []string{core.FolderSource(1)}, MediaType: core.TypeMovie},
		{ID: 26, Source: core.LibraryCollection, CollectionID: 5, MediaType: core.TypeMovie},
		{ID: 27, Source: core.LibraryPlugin, PluginID: "books", KindKey: "book"},
	}
	plain := map[core.LibraryID]bool{core.LibraryMovies: true, 20: true}
	owner := &core.User{ID: 1, IsOwner: true}
	capped := &core.User{ID: 2, MaxContentRating: "PG-13"}
	judged := &core.User{ID: 3}
	shared := &core.User{ID: 4}
	for _, tc := range []struct {
		name   string
		viewer *core.User
		ex     LibraryPageExclusions
		plain  bool
	}{
		{"owner", owner, LibraryPageExclusions{AvailabilityInSQL: true, Keys: []core.RatingKey{core.MovieKey(9)}}, true},
		{"rating limit", capped, LibraryPageExclusions{AvailabilityInSQL: true}, false},
		{"viewer rules", judged, LibraryPageExclusions{AvailabilityInSQL: true}, false},
		{"household genre exclusion", owner, LibraryPageExclusions{AvailabilityInSQL: true, ExcludeGenres: []string{"Horror"}}, false},
		{"share rating limit", shared, LibraryPageExclusions{AvailabilityInSQL: true, Movie: core.Filter{MaxContentRating: "PG"}, Television: core.Filter{MaxContentRating: "PG"}}, false},
		{"availability outside SQL", owner, LibraryPageExclusions{}, false},
	} {
		for _, lib := range libs {
			t.Run(tc.name+"/"+strconv.Itoa(int(lib.ID)), func(t *testing.T) {
				reads := 0
				s := &Service{d: ServiceDeps{
					Active:          func(context.Context, int64) (*core.User, error) { return tc.viewer, nil },
					PluginLibraries: &fakePluginLibraries{libs: libs},
					LibraryPresentation: func(_ core.Presentations, mt core.MediaType) (core.MediaType, string, bool) {
						return mt, "movies", true
					},
					PageExclusions: func(context.Context, *core.User, core.MediaType) LibraryPageExclusions {
						return tc.ex
					},
					ViewerRules: func(u *core.User) (int64, bool) { return 0, u.ID == judged.ID },
					FacetFilter: func(ctx context.Context, f core.Filter, facet string) ([]core.FacetValue, error) {
						reads++
						if facet != "firstCharacter" || !core.TallyOnlyFacetReads(ctx) || !core.SearchLocalOnly(ctx) {
							t.Fatalf("jump counted %q outside an indexed local read", facet)
						}
						return []core.FacetValue{{Key: "A", Count: 2}, {Key: "~", Count: 1}}, nil
					},
				}}
				vals, ok, err := s.LibraryJumpCounts(t.Context(), tc.viewer, strconv.Itoa(int(lib.ID)))
				if err != nil {
					t.Fatal(err)
				}
				want := tc.plain && plain[lib.ID]
				if ok != want || (reads > 0) != want || (want && len(vals) != 2) {
					t.Fatalf("ok = %v after %d tally reads (%v), want %v", ok, reads, vals, want)
				}
				// Listings start at a bucket for exactly these libraries.
				scoped, err := s.LibraryJumpScope(t.Context(), tc.viewer, strconv.Itoa(int(lib.ID)))
				if err != nil || scoped != want || reads > 1 {
					t.Fatalf("scope = %v (%v) after %d reads, want %v", scoped, err, reads, want)
				}
			})
		}
	}
}
