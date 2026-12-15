package experience

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/silo"
	"github.com/braedonsaunders/ether/internal/store"
)

// Model a host exposing the normal collection reader and its bounded visitor
// without the optional shared-card visitor.
type ownedSiloCollections struct {
	core.Collections
	visitOwned func(context.Context, *core.User, core.MediaType, string, int, core.RatingKey, func([]core.Collection) (bool, error)) (bool, error)
}

func (c ownedSiloCollections) VisitOwned(ctx context.Context, user *core.User, typ core.MediaType, query string, size int, after core.RatingKey, visit func([]core.Collection) (bool, error)) (bool, error) {
	return c.visitOwned(ctx, user, typ, query, size, after, visit)
}

func TestSiloLibraryCollectionsWithAndWithoutSharedVisitor(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	cfg := config.Catalog{HideFranchiseCollections: true}
	cat, err := catalog.New(db, nil, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(123), Type: core.TypeMovie, Title: "Fixture movie", Genres: []string{"Drama"}, Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err := cat.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	cardAvailable := true
	src, err := collections.New(db, cat, nil, collections.WithCatalogConfig(func() config.Catalog { return cfg }),
		collections.WithCollectionCardFilter(func(_ context.Context, _ *core.User, typ core.MediaType) (core.Filter, bool, error) {
			if !cardAvailable {
				return core.Filter{}, false, core.ErrNotAvailable
			}
			return core.Filter{Type: typ, LocalOnly: true}, true, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Fixture Collection A", "Fixture Collection B"} {
		_, err = src.CreateSpec(ctx, core.CollectionSpec{
			Name: name, MediaType: "movie", BrowseInApps: true, LocalOnly: true,
			Match: "all", Rules: []core.CollectionRule{{Field: "genre", Op: "is", Value: json.RawMessage(`"Drama"`)}},
			Sources: []core.CollectionSource{{Kind: "catalog"}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	viewer := &core.User{ID: 7, IsOwner: true}
	want, _, err := src.ListPage(ctx, viewer, core.TypeMovie, 0, 10)
	if err != nil || len(want) != 2 {
		t.Fatalf("Plex pager fixture: %+v, %v", want, err)
	}
	for _, tc := range []struct {
		name          string
		source        core.Collections
		cardAvailable bool
	}{
		{"shared visitor", src, true},
		{"unavailable card reader", src, false},
		{"owned visitor", ownedSiloCollections{src, src.VisitOwned}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cardAvailable = tc.cardAvailable
			exp := &Service{d: ServiceDeps{
				Active:      func(context.Context, int64) (*core.User, error) { return viewer, nil },
				Libraries:   []Library{{ID: int(core.LibraryMovies), Name: "Movies", Type: core.TypeMovie}},
				Collections: tc.source, Franchises: cat, Browse: cat.Browse,
				CollectionMemberCounts: cat.CollectionMemberCounts,
			}}
			inst, err := (silo.Frontend{MachineID: "test"}).Mount(ctx, frontend.Host{
				Identity:   frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
				Experience: exp,
			})
			if err != nil {
				t.Fatal(err)
			}
			path := "/api/v2/library/1/collections"
			call := func(query string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodGet, path+query, nil)
				r.Header.Set("Authorization", "Bearer viewer")
				r.Header.Set("X-Profile-Id", "7")
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				return w
			}
			if res := call(""); res.Code != http.StatusOK {
				t.Fatalf("Apple Collections request: %d %s", res.Code, res.Body)
			}
			cursor := ""
			for n, col := range want {
				w := call("?limit=1" + cursor)
				var body struct {
					Collections []struct {
						ID    string
						Count int `json:"item_count"`
					}
					Page struct {
						Next string `json:"next_cursor"`
					}
				}
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil ||
					len(body.Collections) != 1 || body.Collections[0].ID != ids.RatingKeyGUID(col.Key) || body.Collections[0].Count != 1 ||
					(body.Page.Next != "") != (n+1 < len(want)) {
					t.Fatalf("page %d: %d %s", n+1, w.Code, w.Body)
				}
				cursor = "&cursor=" + body.Page.Next
			}
		})
	}
}
