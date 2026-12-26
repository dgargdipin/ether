package experience

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type scopeLibraryFixture struct {
	PluginLibraries
	libraries []core.Library
	batches   [][]core.RatingKey
	members   map[core.RatingKey]bool
	err       error
}

func (f *scopeLibraryFixture) Libraries(context.Context) ([]core.Library, error) {
	return f.libraries, nil
}

func (f *scopeLibraryFixture) MembersOf(_ context.Context, lib core.Library, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	if lib.ID != f.libraries[0].ID {
		panic("membership queried for a library outside the viewer's grants")
	}
	f.batches = append(f.batches, slices.Clone(keys))
	return f.members, f.err
}

// Only the downloaded child proves membership in an Arr library. The
// registered show and another child of the same show cannot prove it.
func TestLibraryTitleScopeBatchesOwnedChildMembership(t *testing.T) {
	ctx := context.Background()
	lib := core.Library{ID: 8, Source: core.LibraryCatalog, MediaType: core.TypeShow, Sources: []string{"arr:fixture"}}
	show := core.Title{Key: core.ShowKey(42), Type: core.TypeShow}
	first := core.Title{Key: core.EpisodeKey(42, 1, 1), ShowKey: show.Key, Type: core.TypeEpisode}
	second := core.Title{Key: core.EpisodeKey(42, 1, 2), ShowKey: show.Key, Type: core.TypeEpisode}
	fixture := &scopeLibraryFixture{
		libraries: []core.Library{lib, {ID: 9, Source: core.LibraryCatalog, MediaType: core.TypeShow}},
		members:   map[core.RatingKey]bool{first.Key: true},
	}
	read := func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error) {
		return map[core.RatingKey]core.Title{show.Key: show}, nil
	}
	vis := BindLibraryTitleScope(Visibility{}, ServiceDeps{PluginLibraries: fixture, CachedGetMany: read,
		LibraryPresentation: func(_ core.Presentations, typ core.MediaType) (core.MediaType, string, bool) {
			return typ, "tvshows", true
		},
	})
	u := &core.User{ID: 7, AllowedLibraries: []core.LibraryID{lib.ID}}
	titles := []core.Title{first, second}
	pass := vis.PrepareTitleScope(ctx, u, titles)
	childCtx, allowed := vis.TitleScope(pass, u, &first)
	scope, scoped := core.LibraryVisibilityScope(childCtx)
	if !allowed || !scoped || !slices.Equal(scope.CatalogueSources, lib.Sources) {
		t.Fatalf("downloaded child admission=%t scope=%+v", allowed, scope)
	}
	if vis.TitleAllowedContext(pass, u, &second) {
		t.Fatal("non-member child was admitted through its shared parent")
	}
	if len(fixture.batches) != 1 || !slices.Equal(fixture.batches[0], []core.RatingKey{first.Key, second.Key}) {
		t.Fatalf("membership batches = %v", fixture.batches)
	}
	fixture.err = errors.New("membership unavailable")
	if got := vis.TitlesAllowedContext(ctx, u, titles); len(got) != 0 {
		t.Fatalf("failed membership batch admitted %+v", got)
	}
	if got := vis.TitlesAllowedContext(ctx, &core.User{IsOwner: true, AllowedLibraries: []core.LibraryID{lib.ID}}, titles); len(got) != 2 || len(fixture.batches) != 2 {
		t.Fatalf("owner titles=%+v membership batches=%v", got, fixture.batches)
	}
}
