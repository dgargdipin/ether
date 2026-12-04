package catalog_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func browseTotal(t *testing.T, c *catalog.Catalog, typ core.MediaType) int {
	t.Helper()
	page, err := c.Browse(context.Background(), core.BrowseQuery{Filter: core.Filter{Type: typ}})
	if err != nil {
		t.Fatalf("Browse %s: %v", typ, err)
	}
	return page.Total
}

// A sync reads only the types that have a TMDB library, and a type that
// gains one catches up on the next pass. Lookups by id keep working for a
// type with no library (a request for one title is not indexing).
func TestSyncFollowsTMDBLibraries(t *testing.T) {
	ctx := context.Background()
	cfg := config.Catalog{Language: "en-US", Region: "US", MinPopularity: 1, MinVotes: 1}
	c := newTestCatalogCfg(t, fakeTMDB(t), cfg)

	c.SetTMDBDemand(func() catalog.TMDBDemand { return catalog.TMDBDemand{Shows: true} })
	if err := c.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if n := browseTotal(t, c, core.TypeMovie); n != 0 {
		t.Fatalf("%d movies indexed with no Movies library", n)
	}
	if n := browseTotal(t, c, core.TypeShow); n == 0 {
		t.Fatal("shows not indexed although a TV Shows library exists")
	}
	if m, err := c.Get(ctx, core.MovieKey(550)); err != nil || m.Title != "Fjord Harbor" {
		t.Fatalf("on-demand movie lookup: %v %v", m.Title, err)
	}

	c.SetTMDBDemand(func() catalog.TMDBDemand { return catalog.TMDBDemand{} })
	if err := c.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := c.FillPending(); got != 0 {
		t.Fatalf("fill backlog %d with no TMDB library", got)
	}

	// A Movies library is added back: the next pass indexes movies.
	c.SetTMDBDemand(func() catalog.TMDBDemand { return catalog.TMDBDemand{Movies: true, Shows: true} })
	if err := c.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if n := browseTotal(t, c, core.TypeMovie); n == 0 {
		t.Fatal("movies did not catch up after a library was added back")
	}
}

// With no library for a type, the background reads for it send no TMDB
// requests at all.
func TestBackgroundWorkSendsNoRequestsWithoutLibraries(t *testing.T) {
	ctx := context.Background()
	base := fakeTMDB(t)
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		base.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	c := newTestCatalogCfg(t, srv, config.Catalog{Language: "en-US", Region: "US", MinPopularity: 1, MinVotes: 1})
	for _, ti := range []core.Title{
		{Key: core.MovieKey(550), IDs: core.IDs{TMDB: 550}, Type: core.TypeMovie, Title: "Fjord Harbor", Year: 2020, Popularity: 50, VoteCount: 200},
		{Key: core.ShowKey(100), IDs: core.IDs{TMDB: 100}, Type: core.TypeShow, Title: "Space Show", Year: 2020, Popularity: 50, VoteCount: 200},
	} {
		if err := c.UpsertTitle(ctx, ti, true); err != nil {
			t.Fatal(err)
		}
	}
	c.SetTMDBDemand(func() catalog.TMDBDemand { return catalog.TMDBDemand{} })
	if _, err := c.WarmDetails(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BackfillHomeReleases(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if err := c.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, p := range paths {
		if strings.HasPrefix(p, "/movie/") || strings.HasPrefix(p, "/tv/") || strings.HasPrefix(p, "/discover/") || strings.HasPrefix(p, "/trending") {
			t.Fatalf("TMDB request %s with no TMDB library", p)
		}
	}
}
