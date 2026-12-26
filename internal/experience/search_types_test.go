package experience

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestSearchCandidateTypesRespectLibraryAccess(t *testing.T) {
	for _, tc := range []struct {
		name            string
		requested, want []core.MediaType
		unserved        []string
		excluded        []core.MediaType
		sections        []core.LibraryID
	}{
		{name: "unsupported", unserved: []string{"musicalbum"}},
		{name: "excluded", requested: []core.MediaType{core.TypeMovie}, excluded: []core.MediaType{core.TypeMovie}},
		{name: "movie", requested: []core.MediaType{core.TypeMovie}, want: []core.MediaType{core.TypeMovie}},
		{name: "episode", requested: []core.MediaType{core.TypeEpisode}, want: []core.MediaType{core.TypeEpisode}},
		{name: "all", want: []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode}},
		{name: "denied movie", requested: []core.MediaType{core.TypeMovie}, sections: []core.LibraryID{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viewer := &core.User{ID: 1, AllowedLibraries: tc.sections}
			var got []core.MediaType
			s := &Service{d: ServiceDeps{
				Active:    func(context.Context, int64) (*core.User, error) { return viewer, nil },
				Libraries: []Library{{ID: 1, Type: core.TypeMovie}, {ID: 2, Type: core.TypeShow}},
				Search: Search{Catalog: func(_ context.Context, _ string, types []core.MediaType, _ int) ([]core.Title, error) {
					got = slices.Clone(types)
					return nil, nil
				}},
			}}
			_, err := s.Search(t.Context(), viewer, core.Device{}, "star", frontend.ItemQuery{Types: tc.requested, UnservedTypes: tc.unserved, ExcludedTypes: tc.excluded})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("catalogue types = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSearchKeepsSharedTitlesAfterCollectionLibraryIsHidden(t *testing.T) {
	viewer := &core.User{ID: 1, AllowedLibraries: []core.LibraryID{1, 9}}
	movie := core.Title{Key: core.MovieKey(123), Title: "Star", Type: core.TypeMovie}
	libs := fakeCollectionLibraries{
		{ID: 8, Source: core.LibraryCollection, MediaType: core.TypeMovie, CollectionID: 21, Hidden: true},
		{ID: 1, Source: core.LibraryBuiltin, MediaType: core.TypeMovie},
	}
	// The first media section is a different custom collection, which is
	// not shared with this viewer.
	visibility := Visibility{SectionFor: func(core.MediaType) (int, bool) { return 11, true }}
	s := &Service{d: ServiceDeps{
		Protocol:        "jellyfin",
		Active:          func(context.Context, int64) (*core.User, error) { return viewer, nil },
		PluginLibraries: libs,
		Visibility:      visibility,
		Search: Search{Visibility: visibility, Catalog: func(context.Context, string, []core.MediaType, int) ([]core.Title, error) {
			return []core.Title{movie}, nil
		}},
	}}
	page, err := s.Search(t.Context(), viewer, core.Device{}, "Star", frontend.ItemQuery{Types: []core.MediaType{core.TypeMovie}})
	if err != nil || len(page.Page.Items) != 1 || page.Page.Items[0].Key != movie.Key {
		t.Fatalf("search after hiding a collection: %+v, %v", page, err)
	}
}
