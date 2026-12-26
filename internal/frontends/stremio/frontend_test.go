package stremio

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

func TestManifestRequiresSurfaceGrantAndProvidesCORS(t *testing.T) {
	identity := frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
		if token != "valid" {
			return nil, errors.New("invalid")
		}
		return &frontend.Viewer{ID: 7}, nil
	}}
	inst, err := (Frontend{}).Mount(context.Background(), frontend.Host{Identity: identity, Experience: frontendtest.Experience{}, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, "/stremio/valid/manifest.json", http.StatusOK},
		{http.MethodGet, "/stremio/invalid/manifest.json", http.StatusUnauthorized},
		{http.MethodOptions, "/stremio/valid/manifest.json", http.StatusNoContent},
	} {
		rec := httptest.NewRecorder()
		inst.Handler().ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != tc.status || rec.Header().Get("Access-Control-Allow-Origin") != "*" || rec.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("%s %s: status=%d headers=%v", tc.method, tc.path, rec.Code, rec.Header())
		}
	}
}

type lazyFixture struct {
	issued               bool
	issuedReq, warmedReq *frontend.PlanRequest
}

func (f *lazyFixture) Issue(_ context.Context, credential string, request frontend.PlanRequest) (string, error) {
	if credential != "grant" || request.Protocol != "stremio" || request.Item.TMDB() != 42 || !request.Intent.Options.DirectPlay {
		return "", errors.New("wrong scope")
	}
	f.issued = true
	f.issuedReq = &request
	return "/sessions/lazy/scoped/file", nil
}
func (f *lazyFixture) Warm(_ context.Context, credential string, request frontend.PlanRequest) {
	if credential == "grant" {
		f.warmedReq = &request
	}
}
func (*lazyFixture) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusPartialContent)
}

func TestStreamUsesLazyCapabilityAndNeverOpensOnDiscovery(t *testing.T) {
	lazy := &lazyFixture{}
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
			if token != "grant" {
				return nil, errors.New("invalid")
			}
			return &frontend.Viewer{ID: 7}, nil
		}},
		Experience: frontendtest.Experience{}, Sessions: frontendtest.Sessions{OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
			t.Fatal("stream discovery opened playback")
			return frontend.Session{}, nil
		}}, LazyStreams: lazy,
		Capabilities: frontendtest.Capabilities{}, ClientIP: func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("192.168.1.7"), true },
		SecurePortalURL: func(context.Context, *http.Request) (string, error) { return "https://ether.example/ether/me", nil },
	}
	inst, err := (Frontend{}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/stremio/grant/stream/movie/tmdb:42.json", nil))
	if w.Code != 200 || !lazy.issued || !strings.Contains(w.Body.String(), "https://ether.example/stremio/sessions/lazy/scoped/file") || strings.Contains(w.Body.String(), "grant") {
		t.Fatalf("response: %d %s", w.Code, w.Body.String())
	}
	// The stream list warms the exact request the lazy URL plays, so the
	// viewer's pick joins a resolve that started before it.
	if lazy.warmedReq == nil || !reflect.DeepEqual(*lazy.warmedReq, *lazy.issuedReq) {
		t.Fatalf("stream list did not warm the issued request: %+v", lazy.warmedReq)
	}
}

func TestCatalogPassesViewerPaginationAndGenreToExperience(t *testing.T) {
	identity := frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
		if token != "valid" {
			return nil, errors.New("invalid")
		}
		return &frontend.Viewer{ID: 7}, nil
	}}
	experience := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "movies", Type: "movie"}}, nil
		},
		LibraryItemsFunc: func(_ context.Context, viewer *frontend.Viewer, device frontend.Device, view string, q frontend.ItemQuery) (frontend.Page, error) {
			if viewer.ID != 7 || device.ID == "" || view != "movies" || q.Offset != 0 || !q.NoTotal || len(q.Filter.Genres) != 1 || q.Filter.Genres[0] != "Drama" {
				t.Fatalf("incorrect request: viewer=%+v device=%+v view=%s q=%+v", viewer, device, view, q)
			}
			item := frontend.Title{Title: "Fixture", Type: "movie"}
			item.IDs.TMDB = 42
			items := make([]frontend.Title, 21)
			for j := range items {
				items[j] = item
				items[j].IDs.TMDB = int64(22 + j)
			}
			return frontend.Page{Items: items}, nil
		},
	}
	inst, err := (Frontend{}).Mount(context.Background(), frontend.Host{Identity: identity, Experience: experience, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stremio/valid/catalog/movie/ether-movies/skip=20&genre=Drama.json", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":"tmdb:42"`) {
		t.Fatalf("catalog: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCatalogUsesSeparateRegistrationsForPathExtras(t *testing.T) {
	const catalog = "/{credential}/catalog/{type}/{id}"
	var query frontend.ItemQuery
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: 7}, nil
		}},
		Experience: frontendtest.Experience{
			ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
				return []frontend.View{{ID: "movies", Type: "movie"}}, nil
			},
			LibraryItemsFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, _ string, q frontend.ItemQuery) (frontend.Page, error) {
				query = q
				return frontend.Page{}, nil
			},
		},
		Sessions: frontendtest.Sessions{},
	}
	inst, err := (Frontend{}).Mount(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, pattern string
		genre         []string
	}{
		{"/ether-movies.json", catalog, nil},
		{"/ether-movies.json?genre=Drama", catalog, []string{"Drama"}},
		{"/ether-movies/genre=Action%2FAdventure.json", catalog + "/{extra...}", []string{"Action/Adventure"}},
	} {
		trace := &perftrace.Request{}
		r := httptest.NewRequestWithContext(perftrace.WithRequest(t.Context(), trace), http.MethodGet, "/stremio/grant/catalog/movie"+tc.path, nil)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK || trace.Registration != "GET "+tc.pattern || !slices.Equal(query.Filter.Genres, tc.genre) {
			t.Errorf("%s: status %d, registration %q, genres %v", tc.path, w.Code, trace.Registration, query.Filter.Genres)
		}
	}
}

func TestMetaRejectsHiddenTitle(t *testing.T) {
	identity := frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
		return &frontend.Viewer{ID: 7}, nil
	}}
	experience := frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
		if req.Viewer.ID != 7 || req.Key.TMDB() != 42 {
			t.Fatalf("wrong request: %+v", req)
		}
		return frontend.ItemDetail{}, frontend.ErrNotFound
	}}
	inst, err := (Frontend{}).Mount(context.Background(), frontend.Host{Identity: identity, Experience: experience, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stremio/valid/meta/movie/tmdb:42.json", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("hidden title returned: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRecentCatalogPagesByReleaseDate(t *testing.T) {
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 7}, nil }}
	experience := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "movies", Type: "movie"}}, nil
		},
		LibraryItemsFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, view string, q frontend.ItemQuery) (frontend.Page, error) {
			if view != "movies" || q.Sort != "released" || !q.Desc || q.Offset != 0 || q.Limit != 100 {
				t.Fatalf("recent query view=%s %+v", view, q)
			}
			item := frontend.Title{Title: "New", Type: "movie"}
			item.IDs.TMDB = 9
			items := make([]frontend.Title, 41)
			for j := range items[:40] {
				items[j].IDs.TMDB = int64(100 + j)
			}
			items[40] = item
			return frontend.Page{Items: items, Total: 41}, nil
		},
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			t.Fatal("recent catalog built the home")
			return nil, nil
		},
	}
	inst, err := (Frontend{}).Mount(context.Background(), frontend.Host{Identity: identity, Experience: experience, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stremio/valid/catalog/movie/ether-recent/skip=40.json", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"id":"tmdb:9"`) {
		t.Fatalf("recent: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSeriesRowUsesShowIdentityWithoutAnItemRead(t *testing.T) {
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 7}, nil }}
	episode := frontend.Title{Key: 99, Type: "episode", Title: "Pilot", ShowKey: 42, ShowTitle: "Visible", ShowYear: 2020}
	episode.ShowIDs.TMDB = 42
	experience := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "shows", Type: "show"}}, nil
		},
		RowsFunc: func(_ context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
			if req.Purpose != frontend.RowContinue {
				t.Fatalf("purpose %q", req.Purpose)
			}
			return []frontend.Row{{Purpose: frontend.RowContinue, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &episode}}}}, nil
		},
		ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
			t.Fatal("episode row read the show")
			return frontend.ItemDetail{}, nil
		},
	}
	inst, err := (Frontend{}).Mount(context.Background(), frontend.Host{Identity: identity, Experience: experience, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stremio/valid/catalog/series/ether-continue.json", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"id":"tmdb:42"`) || !strings.Contains(rec.Body.String(), "Visible") {
		t.Fatalf("series row: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCatalogBodyIsCachedForTheSameFreshness(t *testing.T) {
	calls := 0
	fresh := frontend.PageFreshness{Catalog: 3}
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 7}, nil }},
		Experience: frontendtest.Experience{
			ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
				return []frontend.View{{ID: "movies", Type: "movie"}}, nil
			},
			LibraryItemsFunc: func(context.Context, *frontend.Viewer, frontend.Device, string, frontend.ItemQuery) (frontend.Page, error) {
				calls++
				item := frontend.Title{Title: "Cached", Type: "movie"}
				item.IDs.TMDB = 5
				return frontend.Page{Items: []frontend.Title{item}, Total: 1}, nil
			},
		},
		Sessions:      frontendtest.Sessions{},
		PageFreshness: func() frontend.PageFreshness { return fresh },
	}
	inst, err := (Frontend{}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stremio/valid/catalog/movie/ether-movies.json", nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Cached") {
			t.Fatalf("cached catalog: %d %s", rec.Code, rec.Body.String())
		}
	}
	if calls != 1 {
		t.Fatalf("library reads %d", calls)
	}
	fresh.Catalog++
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stremio/valid/catalog/movie/ether-movies.json", nil))
	if rec.Code != 200 || calls != 2 {
		t.Fatalf("stale cache served: code=%d calls=%d", rec.Code, calls)
	}
}

func TestRowCatalogSkipsUnsupportedEntries(t *testing.T) {
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 7}, nil }}
	title := frontend.Title{Key: 42, Title: "Visible", Type: "movie"}
	title.IDs.TMDB = 42
	experience := frontendtest.Experience{RowsFunc: func(_ context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
		if req.Viewer.ID != 7 || req.Placement != frontend.PlacementHome {
			t.Fatal("wrong row scope")
		}
		return []frontend.Row{{Purpose: frontend.RowContinue, Entries: []frontend.RowEntry{
			{Kind: frontend.RowEntryDirectory, Directory: &frontend.RowDirectory{Title: "Unsupported"}},
			{Kind: frontend.RowEntryTitle, Title: &title},
		}}}, nil
	}, ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
		return []frontend.View{{ID: "movies", Type: "movie"}}, nil
	}}
	inst, err := (Frontend{}).Mount(context.Background(), frontend.Host{Identity: identity, Experience: experience, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stremio/valid/catalog/movie/ether-continue.json", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Visible") || strings.Contains(rec.Body.String(), "Unsupported") {
		t.Fatalf("row: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSeriesMetaPaginatesEpisodes(t *testing.T) {
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 7}, nil }}
	calls := 0
	experience := frontendtest.Experience{
		ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			return frontend.ItemDetail{Title: frontend.Title{Key: req.Key, Title: "Long series", Type: "show"}}, nil
		},
		ChildrenFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, _ frontend.RatingKey, q frontend.ItemQuery) (frontend.Page, error) {
			calls++
			if q.Limit != 500 || !q.Recursive || q.Offset != (calls-1)*500 {
				t.Fatalf("unexpected page query: %+v", q)
			}
			count := min(500, 501-q.Offset)
			items := make([]frontend.Title, count)
			for j := range items {
				key, err := ids.StremioTMDBKey("series", ids.StremioID{Source: "tmdb", ID: "42", HasEpisode: true, Season: 1, Episode: q.Offset + j + 1})
				if err != nil {
					t.Fatal(err)
				}
				items[j] = frontend.Title{Key: key, Type: "episode", Title: "Episode", Season: 1, Episode: q.Offset + j + 1}
			}
			return frontend.Page{Items: items, Total: 501}, nil
		},
	}
	inst, err := (Frontend{}).Mount(context.Background(), frontend.Host{Identity: identity, Experience: experience, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stremio/valid/meta/series/tmdb:42.json", nil))
	if rec.Code != http.StatusOK || calls != 2 || !strings.Contains(rec.Body.String(), `"episode":501`) {
		t.Fatalf("missing episode: status=%d calls=%d", rec.Code, calls)
	}
}

func TestCatalogPaginatesAcrossLibraries(t *testing.T) {
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 7}, nil }}
	experience := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "first", Type: "movie"}, {ID: "second", Type: "movie"}}, nil
		},
		LibraryItemsFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, view string, q frontend.ItemQuery) (frontend.Page, error) {
			if q.Offset != 0 || !q.NoTotal {
				t.Fatalf("unexpected window for %s: %+v", view, q)
			}
			title := frontend.Title{Type: "movie"}
			title.IDs.TMDB = 40
			if view == "first" {
				return frontend.Page{Items: []frontend.Title{title}}, nil
			}
			title.IDs.TMDB = 41
			wanted := frontend.Title{Title: "Second library", Type: "movie"}
			wanted.IDs.TMDB = 42
			return frontend.Page{Items: []frontend.Title{title, wanted}}, nil
		},
	}
	inst, err := (Frontend{}).Mount(context.Background(), frontend.Host{Identity: identity, Experience: experience, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stremio/valid/catalog/movie/ether-movies/skip=2.json", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Second library") {
		t.Fatalf("catalog: %d %s", rec.Code, rec.Body.String())
	}
}

func TestDeepAggregateCatalogUsesIndexedSkip(t *testing.T) {
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 7}, nil }}
	calls := 0
	experience := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{
				{ID: "movies", Type: frontend.TypeMovie, GeneratedCatalogue: true},
				{ID: "custom", Type: frontend.TypeMovie},
			}, nil
		},
		LibraryItemsFunc: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, view string, q frontend.ItemQuery) (frontend.Page, error) {
			calls++
			if view != "movies" || !q.IndexedOnly || !q.NoTotal || !q.SuppressExpand || !frontend.StoredArtwork(ctx) || q.Offset != 10000 || q.Limit != 100 {
				t.Fatalf("expected one indexed window at the requested offset, got %s %+v", view, q)
			}
			items := make([]frontend.Title, q.Limit)
			for j := range items {
				id := int64(q.Offset + j + 1)
				items[j] = frontend.Title{Key: frontend.MovieKey(id), Type: frontend.TypeMovie, Title: "Movie"}
				items[j].IDs.TMDB = id
			}
			return frontend.Page{Items: items}, nil
		},
	}
	inst, err := (Frontend{}).Mount(context.Background(), frontend.Host{Identity: identity, Experience: experience, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stremio/valid/catalog/movie/ether-movies/skip=10000.json", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || calls != 1 || strings.Count(body, `"id":"tmdb:`) != 100 || !strings.Contains(body, `"id":"tmdb:10001"`) || !strings.Contains(body, `"id":"tmdb:10100"`) {
		t.Fatalf("catalog: status=%d calls=%d body=%s", rec.Code, calls, body)
	}
}

func TestDeepAggregateCatalogDeduplicatesAcrossLibraryBoundary(t *testing.T) {
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 7}, nil }}
	movie := func(id int64) frontend.Title {
		title := frontend.Title{Key: frontend.MovieKey(id), Type: frontend.TypeMovie, Title: "Movie"}
		title.IDs.TMDB = id
		return title
	}
	var reads []string
	experience := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{
				{ID: "movies", Type: frontend.TypeMovie, GeneratedCatalogue: true},
				{ID: "custom", Type: frontend.TypeMovie},
			}, nil
		},
		LibraryItemsFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, view string, q frontend.ItemQuery) (frontend.Page, error) {
			switch {
			case view == "movies" && q.IndexedOnly && q.Offset == 100:
				reads = append(reads, "indexed window")
				return frontend.Page{Items: []frontend.Title{movie(101)}}, nil
			case view == "movies" && !q.IndexedOnly && q.Offset == 0:
				reads = append(reads, "first library prefix")
				items := make([]frontend.Title, 100)
				for j := range items {
					items[j] = movie(int64(j + 1))
				}
				return frontend.Page{Items: items}, nil
			case view == "movies" && !q.IndexedOnly && q.Offset == 100:
				reads = append(reads, "first library tail")
				return frontend.Page{Items: []frontend.Title{movie(101)}}, nil
			case view == "custom" && !q.IndexedOnly && q.Offset == 0:
				reads = append(reads, "second library")
				return frontend.Page{Items: []frontend.Title{movie(1), movie(101), movie(102)}}, nil
			default:
				t.Fatalf("unexpected library window: %s %+v", view, q)
				return frontend.Page{}, nil
			}
		},
	}
	inst, err := (Frontend{}).Mount(context.Background(), frontend.Host{Identity: identity, Experience: experience, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stremio/valid/catalog/movie/ether-movies/skip=100.json", nil))
	if want := []string{"indexed window", "first library prefix", "first library tail", "second library"}; !slices.Equal(reads, want) {
		t.Fatalf("library reads = %q, want %q", reads, want)
	}
	body := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Count(body, `"id":"tmdb:`) != 2 || strings.Contains(body, `"id":"tmdb:1"`) || !strings.Contains(body, `"id":"tmdb:101"`) || strings.Index(body, `"id":"tmdb:102"`) <= strings.Index(body, `"id":"tmdb:101"`) {
		t.Fatalf("catalog: status=%d body=%s", rec.Code, body)
	}
}

func TestIMDbEpisodeUsesPolicyCheckedExternalResolution(t *testing.T) {
	lazy := &lazyFixture{}
	experience := frontendtest.Experience{ResolveExternalFunc: func(_ context.Context, viewer *frontend.Viewer, device frontend.Device, req frontend.ExternalRequest) (frontend.RatingKey, error) {
		if viewer.ID != 7 || device.ID == "" || req.Source != "imdb" || req.ID != "tt1234567" || req.Type != "show" || req.Season == nil || *req.Season != 2 || req.Episode == nil || *req.Episode != 3 {
			t.Fatalf("unexpected resolution: %+v", req)
		}
		return ids.StremioTMDBKey("series", ids.StremioID{Source: "tmdb", ID: "42", HasEpisode: true, Season: 2, Episode: 3})
	}}
	host := frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 7}, nil }}, Experience: experience, Sessions: frontendtest.Sessions{}, LazyStreams: lazy, Capabilities: frontendtest.Capabilities{}, ClientIP: func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("192.168.1.7"), true }, SecurePortalURL: func(context.Context, *http.Request) (string, error) { return "https://ether.example/ether/me", nil }}
	inst, err := (Frontend{}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stremio/grant/stream/series/tt1234567:2:3.json", nil))
	if rec.Code != http.StatusOK || !lazy.issued {
		t.Fatalf("stream: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCatalogArtworkUsesScopedImageGrant(t *testing.T) {
	title := frontend.Title{Key: 42, Title: "Visible", Type: "movie"}
	title.IDs.TMDB = 42
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 7}, nil }},
		Experience: frontendtest.Experience{ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "movies", Type: "movie"}}, nil
		}, LibraryItemsFunc: func(context.Context, *frontend.Viewer, frontend.Device, string, frontend.ItemQuery) (frontend.Page, error) {
			return frontend.Page{Items: []frontend.Title{title}, Total: 1}, nil
		}},
		Sessions: frontendtest.Sessions{}, SecurePortalURL: func(context.Context, *http.Request) (string, error) { return "https://ether.example/ether/me", nil },
		ImageGrants: frontendtest.ImageGrants{IssueBatchFunc: func(_ context.Context, req frontend.ImageBatchRequest) ([]frontend.ImageBatchItem, error) {
			if req.Credential != "grant" || len(req.Items) != 1 || req.Items[0] != 42 || req.Device.ID == "" {
				t.Fatalf("bad image scope: %+v", req)
			}
			return []frontend.ImageBatchItem{{Item: 42, Authoritative: true, Images: []frontend.GrantedImage{{Secret: "opaque-image"}}}}, nil
		}, ServeFunc: func(w http.ResponseWriter, _ *http.Request, secret string) {
			if secret != "opaque-image" {
				t.Fatal(secret)
			}
			_, _ = w.Write([]byte("poster"))
		}},
	}
	inst, err := (Frontend{}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stremio/grant/catalog/movie/ether-movies.json", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "https://ether.example/stremio/image/opaque-image") || strings.Contains(rec.Body.String(), "/grant/") {
		t.Fatalf("catalog: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stremio/image/opaque-image", nil))
	if rec.Code != 200 || rec.Body.String() != "poster" {
		t.Fatalf("poster: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSeriesMetadataUsesCanonicalKeysForVirtualOrder(t *testing.T) {
	key, err := ids.StremioTMDBKey("series", ids.StremioID{Source: "tmdb", ID: "42", HasEpisode: true, Season: 3, Episode: 8})
	if err != nil {
		t.Fatal(err)
	}
	host := frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 7}, nil }}, Sessions: frontendtest.Sessions{}, Experience: frontendtest.Experience{
		ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			return frontend.ItemDetail{Title: frontend.Title{Key: req.Key, Title: "Series", Type: "show"}}, nil
		},
		ChildrenFunc: func(context.Context, *frontend.Viewer, frontend.Device, frontend.RatingKey, frontend.ItemQuery) (frontend.Page, error) {
			return frontend.Page{Items: []frontend.Title{{Key: key, Type: "episode", Title: "Episode", Season: 1, Episode: 2}}, Total: 1}, nil
		},
	}}
	inst, err := (Frontend{}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stremio/grant/meta/series/tmdb:42.json", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"id":"ether:`+key.String()+`"`) || !strings.Contains(rec.Body.String(), `"season":1`) || !strings.Contains(rec.Body.String(), `"episode":2`) {
		t.Fatalf("metadata: %d %s", rec.Code, rec.Body.String())

	}
}

func TestRegisteredRoutesMatchMountedFrontend(t *testing.T) {
	got, err := RegisteredRoutes()
	if err != nil {
		t.Fatal(err)
	}
	inst, err := (Frontend{}).Mount(context.Background(), frontend.Host{Identity: frontendtest.Identity{}, Experience: frontendtest.Experience{}, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	actual := inst.(frontend.RouteSource).Routes()
	if !slices.Equal(got, actual) {
		t.Fatalf("inventory differs: %+v vs %+v", got, actual)

	}
}

func TestOnlyAuthenticatedClientsAreCounted(t *testing.T) {
	var seen []string
	host := frontend.Host{Identity: frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
		if token != "valid" {
			return nil, errors.New("invalid")
		}
		return &frontend.Viewer{ID: 7}, nil
	}}, Experience: frontendtest.Experience{}, Sessions: frontendtest.Sessions{}, ClientSeen: func(id string) { seen = append(seen, id) }}
	inst, err := (Frontend{}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	for _, credential := range []string{"invalid", "valid", "valid"} {
		inst.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/stremio/"+credential+"/manifest.json", nil))
	}
	if len(seen) != 2 || seen[0] == "" || seen[0] != seen[1] || strings.Contains(seen[0], "valid") {
		t.Fatalf("unexpected clients: %+v", seen)
	}
}

// The stream names the version Ether plays, with the label the other apps
// show (#188); without a known version it is left out.
func TestStreamNamesTheAutoVersion(t *testing.T) {
	for _, tc := range []struct {
		versions []frontend.Version
		want     string
	}{
		{[]frontend.Version{{ID: "r1", Name: "Auto · 1080p WEB-DL · DD+ 5.1"}, {ID: "r2", Name: "4K Dolby Vision Remux"}}, `"description":"Auto · 1080p WEB-DL · DD+ 5.1"`},
		{nil, ""},
	} {
		host := frontend.Host{
			Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
				return &frontend.Viewer{ID: 7}, nil
			}},
			Experience: frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
				if !req.OmitArtwork {
					t.Error("stream label requested artwork")
				}
				return frontend.ItemDetail{Versions: tc.versions}, nil
			}},
			Sessions: frontendtest.Sessions{}, LazyStreams: &lazyFixture{},
			Capabilities: frontendtest.Capabilities{}, ClientIP: func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("192.168.1.7"), true },
			SecurePortalURL: func(context.Context, *http.Request) (string, error) { return "https://ether.example/ether/me", nil },
		}
		inst, err := (Frontend{}).Mount(context.Background(), host)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/stremio/grant/stream/movie/tmdb:42.json", nil))
		body := w.Body.String()
		if w.Code != 200 || (tc.want != "" && !strings.Contains(body, tc.want)) || (tc.want == "" && strings.Contains(body, "description")) {
			t.Fatalf("response: %d %s", w.Code, body)
		}
	}
}

func (f *lazyFixture) IssueHLS(_ context.Context, credential string, request frontend.PlanRequest, output frontend.StreamRequest) (string, error) {
	if credential != "grant" || request.Protocol != "stremio" || request.Item.TMDB() != 42 || output.Format != frontend.StreamHLS {
		return "", errors.New("wrong HLS scope")
	}
	f.issuedReq = &request
	return "/sessions/lazy/scoped/hls/master.m3u8", nil
}

func TestStreamDeliveryForNativeAndWebClients(t *testing.T) {
	lazy := &lazyFixture{}
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: 7}, nil
		}},
		Experience: frontendtest.Experience{}, Sessions: frontendtest.Sessions{}, LazyStreams: lazy,
		Capabilities: frontendtest.Capabilities{BuildFunc: func(_ context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			device := req.Device
			c := frontend.ClientCaps{Protocol: device.Protocol, Product: device.Product, Platform: device.Platform, AudioCodecs: device.AudioCodecs, VideoCodecs: device.VideoCodecs, Containers: device.Containers}
			defaults := frontend.PlaybackDefaultsForClient(c, nil)
			if len(c.AudioCodecs) == 0 && defaults.ID != "generic" {
				c.AudioCodecs, c.VideoCodecs, c.Containers = defaults.Audio, defaults.Video, defaults.Containers
			}
			return frontend.CapabilityResult{Client: c}, nil
		}},
		ClientIP:        func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("192.168.1.7"), true },
		SecurePortalURL: func(context.Context, *http.Request) (string, error) { return "https://ether.example/ether/me", nil },
	}
	inst, err := (Frontend{}).Mount(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	const browser = "Mozilla/5.0 (Windows NT 10.0) AppleWebKit/537.36 Chrome/131.0.0.0 Safari/537.36"
	for _, tc := range []struct {
		name, agent, origin string
		web                 bool
	}{
		{name: "Nuvio TV", agent: "Nuvio/1.2.0"},
		{name: "Nuvio iOS", agent: "Nuvio/1.2.0 CFNetwork/1568.100.1"},
		{name: "Stremio Android", agent: "okhttp/4.12.0"},
		{name: "Stremio desktop", agent: "libmpv"},
		{name: "Unidentified WebView", agent: browser},
		{name: "Unidentified add-on client"},
		{name: "Stremio Web", agent: browser, origin: "https://web.stremio.com", web: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lazy.issuedReq = nil
			req := httptest.NewRequest(http.MethodGet, "/stremio/grant/stream/movie/tmdb:42.json", nil)
			req.Header.Set("User-Agent", tc.agent)
			req.Header.Set("Origin", tc.origin)
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, req)
			if w.Code != http.StatusOK || lazy.issuedReq == nil {
				t.Fatalf("stream response = %d %s", w.Code, w.Body.String())
			}
			for _, codec := range []string{"ac3", "eac3", "dts", "dtshd"} {
				info := frontend.MediaInfo{Container: "mkv", Streams: []frontend.StreamInfo{
					{Index: 0, Type: "video", Codec: "h264", Height: 1080},
					{Index: 1, Type: "audio", Codec: codec, Channels: 6},
				}}
				plan := lazy.issuedReq
				d := frontend.DecideTranscode(info, plan.Caps, plan.Intent.Options, frontend.TranscodePolicy{})
				if tc.web {
					if !strings.Contains(w.Body.String(), "/hls/master.m3u8") || plan.Intent.Options.Protocol != frontend.ProtocolHLS ||
						d.Container != "fmp4" || !d.VideoCopy || d.AudioCopy || d.AudioCodec != "aac" {
						t.Fatalf("web %s decision = %+v, response = %s", codec, d, w.Body.String())
					}
				} else if !strings.Contains(w.Body.String(), "/scoped/file") || !d.VideoCopy || !d.AudioCopy || d.AudioCodec != codec || d.Container != "mkv" ||
					d.Kind != frontend.DecisionDirectPlay {
					t.Fatalf("native %s decision = %+v, response = %s", codec, d, w.Body.String())
				}
			}
		})
	}
}
