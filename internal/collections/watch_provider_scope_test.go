package collections_test

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
)

// A streaming-service collection scoped to one library holds and is typed as
// that library's kind. The template's "movie" and "show" scopes stand for the
// whole catalogue, so keeping them beside the library makes it mixed again.
func TestWatchProviderLibraryScopeKeepsItsKind(t *testing.T) {
	sections := collections.WithLibrarySections(func(context.Context) map[int]core.MediaType {
		return map[int]core.MediaType{1: core.TypeMovie, 2: core.TypeShow}
	})
	members := collections.WithScopeMembers(func(_ context.Context, id core.LibraryID, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
		out := map[core.RatingKey]bool{}
		for _, key := range keys {
			if id == 1 && key.Kind() == core.KindMovie || id == 2 && key.Kind() == core.KindShow {
				out[key] = true
			}
		}
		return out, nil
	})
	kinds := func(p *core.CollectionPreview) (films, shows int) {
		for _, item := range p.Items {
			if item.Type == core.TypeShow {
				shows++
			} else {
				films++
			}
		}
		return films, shows
	}
	for _, c := range []struct {
		name         string
		scope        []string
		media        string
		films, shows bool
	}{
		{"films", []string{"library:1"}, "movie", true, false},
		{"series", []string{"library:2"}, "show", false, true},
		{"library with the template scopes", []string{"library:1", "movie", "show"}, "mixed", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, withOpts(sections, members))
			sp := spec("Netflix", "mixed", []core.CollectionSource{{Kind: "watchProvider", ID: 8, Label: "Netflix"}})
			sp.ContentScope = c.scope
			saved, err := e.svc.CreateSpec(e.ctx, sp)
			if err != nil {
				t.Fatal(err)
			}
			if saved.MediaType != c.media {
				t.Fatalf("saved media type %q, want %q", saved.MediaType, c.media)
			}
			p, err := e.svc.Preview(e.ctx, *saved, 60)
			if err != nil {
				t.Fatal(err)
			}
			films, shows := kinds(p)
			if films > 0 != c.films || shows > 0 != c.shows {
				t.Fatalf("preview holds %d films and %d shows: %v", films, shows, titlesOf(p))
			}
		})
	}
}
