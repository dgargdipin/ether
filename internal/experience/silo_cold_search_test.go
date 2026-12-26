package experience

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/silo"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func TestSiloSearchFindsMovieOutsideLocalCatalogue(t *testing.T) {
	t.Run("fallback", func(t *testing.T) { testSiloSearchFindsMovieOutsideLocalCatalogue(t, false) })
	t.Run("indexed", func(t *testing.T) { testSiloSearchFindsMovieOutsideLocalCatalogue(t, true) })
}

func testSiloSearchFindsMovieOutsideLocalCatalogue(t *testing.T, indexed bool) {
	ctx := t.Context()
	db := store.OpenTest(t)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/movie":
			if r.URL.Query().Get("query") != "The Social Reckoning" {
				t.Error("unexpected title query")
			}
			_, _ = w.Write([]byte(`{"total_pages":1,"results":[{"id":1281331,"title":"The Social Reckoning","release_date":"2026-10-09","vote_count":100,"popularity":10}]}`))
		case "/movie/1281331":
			_, _ = w.Write([]byte(`{"id":1281331,"title":"The Social Reckoning","release_date":"2026-10-09","vote_count":100,"popularity":10,"release_dates":{"results":[{"iso_3166_1":"US","release_dates":[{"type":4,"release_date":"2026-11-24T00:00:00Z"}]}]}}`))
		case "/genre/movie/list":
			_, _ = w.Write([]byte(`{"genres":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(provider.Close)
	client := tmdb.New("testkey", nil, tmdb.WithBaseURL(provider.URL))
	t.Cleanup(client.Close)
	cat, err := catalog.New(db, client, config.Catalog{ReleaseMode: config.ModeDigital}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.WaitRefreshes)
	cat.SetNow(func() time.Time { return time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC) })
	viewer := &core.User{ID: 231}
	deps := ServiceDeps{
		Active:     func(context.Context, int64) (*core.User, error) { return viewer, nil },
		Libraries:  []Library{{ID: 1, Type: core.TypeMovie}},
		Visibility: Visibility{GetTitle: cat.CachedGet, SectionFor: func(core.MediaType) (int, bool) { return 1, true }},
		Search:     Search{Catalog: cat.Search, Details: cat.SearchDetails},
		Get: func(ctx context.Context, _ *core.User, k core.RatingKey) (*core.Title, error) {
			return cat.CachedGet(ctx, k)
		},
		Children: func(context.Context, *core.User, core.RatingKey) ([]core.Title, error) { return nil, nil },
		State:    serviceState{}, Rows: &RowsService{}, Protocol: "silo",
		NoProviderWait: func(ctx context.Context) context.Context {
			return core.WithLocalResponse(catalog.WithReadWaitBudget(ctx, 0))
		},
	}
	if indexed {
		deps.StoredRootSearchPage = cat.StoredRootSearchPage
		deps.PageExclusions = func(context.Context, *core.User, core.MediaType) LibraryPageExclusions {
			return LibraryPageExclusions{}
		}
	}
	service, err := NewService(deps)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := (silo.Frontend{MachineID: "test"}).Mount(ctx, frontend.Host{Experience: service, Sessions: frontendtest.Sessions{}, Identity: frontendtest.Identity{
		ResolveFunc: func(context.Context, string) (*core.User, error) {
			return viewer, nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close(context.Background())
	r := httptest.NewRequest("GET", "/api/v2/catalog?q=The+Social+Reckoning", nil)
	r.Header.Set("Authorization", "Bearer grant")
	r.Header.Set("X-Silo-Device-Id", "tv")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "The Social Reckoning") {
		t.Fatalf("search response %d: %s", w.Code, w.Body.String())
	}
}
