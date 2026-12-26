package collections_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

func TestCollectionHeadersRespectGrantedLibraryRules(t *testing.T) {
	lib := core.Library{
		ID: 1001, Source: core.LibraryCatalog, MediaType: core.TypeMovie,
		Rules: []core.LibraryExclusion{{
			Name: "Hide horror", Action: "hide", MediaType: "movie", Match: "all",
			Rules: []core.CollectionRule{rl("genre", "is", "Horror")},
		}},
	}
	filter := experience.NewCollectionCardFilter(
		func(context.Context) []core.Library { return []core.Library{lib} },
		func(context.Context, *core.User, core.MediaType) experience.LibraryPageExclusions {
			return experience.LibraryPageExclusions{}
		},
	)
	e := newEnv(t, withOpts(collections.WithCollectionCardFilter(filter)))
	keys := make([]core.RatingKey, 0, 2)
	for _, genre := range []string{"Family", "Horror"} {
		sp := spec(genre+" movies", "movie", catalogSource(), rl("genre", "is", genre))
		sp.LocalOnly = true
		saved, err := e.svc.CreateSpecDeferred(e.ctx, sp)
		if err != nil {
			t.Fatal(err)
		}
		key, err := core.ParseRatingKey(saved.RatingKey)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	family, horror := keys[0], keys[1]
	for _, tc := range []struct {
		name       string
		viewer     *core.User
		wantHorror bool
	}{
		{name: "single grant", viewer: &core.User{ID: 2, AllowedLibraries: []core.LibraryID{lib.ID}}},
		{name: "unrestricted viewer", viewer: &core.User{ID: 3}, wantHorror: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cards, err := e.svc.CollectionCardHeaders(e.ctx, tc.viewer, keys)
			if err != nil {
				t.Fatal(err)
			}
			reads, err := e.svc.CollectionReadHeaders(e.ctx, tc.viewer, keys, true)
			if err != nil {
				t.Fatal(err)
			}
			if cards[family] == nil || reads[family] == nil || reads[family].ChildCount < 1 {
				t.Fatal("missing Family card or exact-count header")
			}
			if got := cards[horror] != nil; got != tc.wantHorror {
				t.Errorf("Horror card present = %v, want %v", got, tc.wantHorror)
			}
			if got := reads[horror] != nil; got != tc.wantHorror {
				t.Errorf("Horror exact-count header present = %v, want %v", got, tc.wantHorror)
			}
		})
	}
}

func TestCollectionCardProbesLiveFacetWithoutMaterializingMembers(t *testing.T) {
	e := newEnv(t, withOpts(collections.WithCollectionCardFilter(func(_ context.Context, u *core.User, typ core.MediaType) (core.Filter, bool, error) {
		f := core.Filter{Type: typ, LocalOnly: true}
		if !u.IsOwner {
			f.ExcludeGenres = []string{"Science Fiction"}
		}
		return f, true, nil
	})))
	sp := spec("Science Fiction cards", "movie", catalogSource(), rl("genre", "is", "Science Fiction"))
	sp.LocalOnly = true
	sp.Folder = "Science fiction"
	sp.Artwork = core.CollectionArtwork{Mode: "custom", URL: "/custom-card.jpg"}
	saved, err := e.svc.CreateSpecDeferred(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	key, err := core.ParseRatingKey(saved.RatingKey)
	if err != nil {
		t.Fatal(err)
	}
	db := e.db.(*sql.DB)
	for _, viewer := range []*core.User{{ID: 1, IsOwner: true}, {ID: 2}} {
		headers, err := e.svc.CollectionCardHeaders(e.ctx, viewer, []core.RatingKey{key})
		if err != nil {
			t.Fatal(err)
		}
		h := headers[key]
		if viewer.IsOwner {
			if h == nil || h.PosterPath != sp.Artwork.URL || h.ChildCount == 0 {
				t.Fatalf("missing owner card or assigned artwork: %+v", h)
			}
		} else if h != nil {
			t.Fatal("a facet with no visible titles produced a card")
		}
	}
	var listed bool
	_, err = e.svc.VisitSharedCollections(e.ctx, &core.User{ID: 1, IsOwner: true}, core.TypeMovie, "science fiction cards", 1, 0, func(cols []core.Collection) (bool, error) {
		if len(cols) != 1 || cols[0].Key != key || cols[0].Folder != sp.Folder {
			t.Fatalf("unexpected indexed collection page: %+v", cols)
		}
		listed = true
		return true, nil
	})
	if err != nil || !listed {
		t.Fatalf("shared collection was not listed: %v", err)
	}
	var built bool
	if err := db.QueryRowContext(e.ctx, "SELECT EXISTS (SELECT 1 FROM collections_members WHERE spec_id=?)", key.TMDB()).Scan(&built); err != nil || built {
		t.Fatalf("reading cards materialized facet members: built=%v err=%v", built, err)
	}
	sp.BrowseInApps = false
	if _, err := e.svc.UpdateSpec(e.ctx, saved.ID, sp); err != nil {
		t.Fatal(err)
	}
	headers, err := e.svc.CollectionCardHeaders(e.ctx, owner, []core.RatingKey{key})
	if err != nil || headers[key] != nil {
		t.Fatalf("hidden collection appeared in cards: %v (%v)", headers[key], err)
	}
	keys, err := e.svc.FindCollectionCardKeys(e.ctx, "Science", 10)
	if err != nil || len(keys) != 0 {
		t.Fatalf("hidden collection appeared in card name matches: %v (%v)", keys, err)
	}

}

func TestCollectionCardsAreProvedOncePerRequest(t *testing.T) {
	e := newEnv(t, withOpts(collections.WithCollectionCardFilter(func(_ context.Context, _ *core.User, typ core.MediaType) (core.Filter, bool, error) {
		return core.Filter{Type: typ, LocalOnly: true}, true, nil
	})))
	sp := spec("Science Fiction cards", "movie", catalogSource(), rl("genre", "is", "Science Fiction"))
	sp.LocalOnly = true
	saved, err := e.svc.CreateSpecDeferred(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	key, err := core.ParseRatingKey(saved.RatingKey)
	if err != nil {
		t.Fatal(err)
	}
	read := func(ctx context.Context) *core.Collection {
		t.Helper()
		cards, err := e.svc.CollectionCardHeaders(ctx, owner, []core.RatingKey{key})
		if err != nil {
			t.Fatal(err)
		}
		return cards[key]
	}
	request := reqmemo.With(e.ctx)
	first := read(request)
	if first == nil {
		t.Fatal("missing card")
	}
	title := first.Title
	first.Title = "changed by its caller"
	sp.BrowseInApps = false
	if _, err := e.svc.UpdateSpec(e.ctx, saved.ID, sp); err != nil {
		t.Fatal(err)
	}
	if again := read(request); again == nil || again.Title != title {
		t.Fatalf("the same request read its card again or shared it: %+v", again)
	}
	if later := read(reqmemo.With(e.ctx)); later != nil {
		t.Fatalf("a later request kept the hidden card: %+v", later)
	}
}
