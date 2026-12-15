package vela

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/store"
)

// jumpFixtureTitles cover the collation's edges: leading articles, accents
// and ligatures, digits, leading punctuation and non-Latin scripts.
var jumpFixtureTitles = []string{
	"The Avengers", "Amélie", "#Alive", "An American Tail", "Ångström",
	"Bad Boys", "Brazil", "Casablanca", "Élite Squad", "A Quiet Place",
	"Øresund", "Zodiac", "12 Angry Men", "2001: A Space Odyssey", "9",
	"千と千尋の神隠し", "Ωmega", "Æon Flux", "🎬",
}

// jumpFixtureBuckets is where each fixture title belongs.
var jumpFixtureBuckets = map[string]string{
	"The Avengers": "A", "Amélie": "A", "#Alive": "A", "An American Tail": "A", "Ångström": "A",
	"Bad Boys": "B", "Brazil": "B", "Casablanca": "C", "Élite Squad": "E", "A Quiet Place": "Q",
	"Øresund": "O", "Zodiac": "Z", "12 Angry Men": "#", "2001: A Space Odyssey": "#", "9": "#",
	"千と千尋の神隠し": "~", "Ωmega": "~", "Æon Flux": "A", "🎬": "~",
}

// jumpIdentity signs every request with "token" in as viewer. Without a
// family the grant has no live refresh family, which paged routes refuse.
type jumpIdentity struct {
	frontend.SurfaceIdentity
	viewer   core.User
	noFamily bool
}

func (id jumpIdentity) ResolveDevice(_ context.Context, token string, _ frontend.Device) (*frontend.Viewer, time.Time, error) {
	if token != "token" {
		return nil, time.Time{}, frontend.ErrUnauthorized
	}
	v := id.viewer
	return &v, time.Now().Add(time.Hour), nil
}

func (id jumpIdentity) GrantScope(context.Context, string, frontend.Device) (string, error) {
	if id.noFamily {
		return "", frontend.ErrUnauthorized
	}
	return "family", nil
}

func (id jumpIdentity) GrantScopeCurrent(context.Context, string, frontend.Device) (*frontend.Viewer, error) {
	if id.noFamily {
		return nil, frontend.ErrUnauthorized
	}
	v := id.viewer
	return &v, nil
}

type jumpFixture struct{ handler http.Handler }

func mountJumpFixture(t *testing.T, identity jumpIdentity, exp frontend.Experience) jumpFixture {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE vela_replays(key TEXT PRIMARY KEY,digest TEXT NOT NULL,response BLOB,expires INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	inst, err := (Frontend{DB: db, ReplayKey: make([]byte, 32)}).Mount(context.Background(), frontend.Host{Identity: identity, Experience: exp, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	return jumpFixture{handler: inst.Handler()}
}

// newJumpFixture serves the fixture titles as library 1 (Movies) of a real
// catalogue, beside an empty library 2 (Shows), to viewer.
func newJumpFixture(t *testing.T, viewer core.User, ex experience.LibraryPageExclusions, noFamily bool) jumpFixture {
	t.Helper()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for n, name := range jumpFixtureTitles {
		title := core.Title{Key: core.MovieKey(int64(n + 1)), Type: core.TypeMovie, Title: name, Year: 1990 + n, Released: time.Date(1990+n, 6, 1, 0, 0, 0, 0, time.UTC), ContentRating: "R", Genres: []string{"Drama"}}
		if err := cat.UpsertTitle(t.Context(), title, true); err != nil {
			t.Fatal(err)
		}
	}
	exp := jumpService(t, viewer, experience.ServiceDeps{
		Browse:       cat.Browse,
		CountWatched: cat.CountWatched,
		FacetFilter:  cat.FacetFilter,
		Get: func(ctx context.Context, _ *core.User, k core.RatingKey) (*core.Title, error) {
			return cat.CachedGet(ctx, k)
		},
		CachedGet: cat.CachedGet,
		Children: func(context.Context, *core.User, core.RatingKey) ([]core.Title, error) {
			return nil, nil
		},
		Libraries: []experience.Library{{ID: 1, Name: "Movies", Type: core.TypeMovie}, {ID: 2, Name: "Shows", Type: core.TypeShow}},
		PageExclusions: func(context.Context, *core.User, core.MediaType) experience.LibraryPageExclusions {
			return ex
		},
	})
	return mountJumpFixture(t, jumpIdentity{viewer: viewer, noFamily: noFamily}, exp)
}

// jumpService is detailColdService for viewer.
func jumpService(t *testing.T, viewer core.User, d experience.ServiceDeps) *experience.Service {
	t.Helper()
	d.Active = func(context.Context, int64) (*core.User, error) { u := viewer; return &u, nil }
	d.State = detailColdState{}
	d.Rows = &experience.RowsService{}
	d.Protocol = "vela"
	d.Search.Catalog = func(context.Context, string, []core.MediaType, int) ([]core.Title, error) { return nil, nil }
	d.Visibility = experience.Visibility{GetTitle: d.CachedGet, SectionFor: func(core.MediaType) (int, bool) { return 1, true }}
	d.NoProviderWait = func(ctx context.Context) context.Context {
		return core.WithLocalResponse(catalog.WithReadWaitBudget(ctx, 0))
	}
	s, err := experience.NewService(d)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func ownerJumpFixture(t *testing.T) jumpFixture {
	return newJumpFixture(t, core.User{ID: 1, Username: "viewer", IsOwner: true}, experience.LibraryPageExclusions{AvailabilityInSQL: true}, false)
}

func (f jumpFixture) request(t *testing.T, target, token string) (int, object) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, target, nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	r.Header.Set("X-Vela-Device-Id", "device")
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	var out object
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("GET %s = %d %q: %v", target, w.Code, w.Body.String(), err)
	}
	return w.Code, out
}

func (f jumpFixture) get(t *testing.T, target string) (int, object) {
	t.Helper()
	return f.request(t, target, "token")
}

func problemCode(out object) any {
	e, _ := out["error"].(map[string]any)
	return e["code"]
}

// walk reads every page of a listing, returning its titles in order and
// the total of its first page (-1 when absent).
func (f jumpFixture) walk(t *testing.T, target string) ([]string, int) {
	t.Helper()
	var names []string
	total := -1
	path := target
	for page := 0; ; page++ {
		status, out := f.get(t, path)
		if status != http.StatusOK {
			t.Fatalf("GET %s = %d %v", path, status, out)
		}
		if n, ok := out["total"].(float64); ok && page == 0 {
			total = int(n)
		}
		for _, entry := range out["items"].([]any) {
			names = append(names, entry.(map[string]any)["title"].(map[string]any)["name"].(string))
		}
		next, more := out["nextCursor"].(string)
		if !more {
			return names, total
		}
		path = target + "&cursor=" + url.QueryEscape(next)
	}
}

func TestVelaLibraryJumpIndex(t *testing.T) {
	f := ownerJumpFixture(t)
	all, listed := f.walk(t, "/vela/v0/libraries/1/items?sort=title&limit=50")
	status, out := f.get(t, "/vela/v0/libraries/1/jump?sort=title&direction=asc")
	if status != http.StatusOK {
		t.Fatalf("jump = %d %v", status, out)
	}
	want := map[string]int{}
	for _, name := range jumpFixtureTitles {
		want[jumpFixtureBuckets[name]]++
	}
	var keys []string
	sum, offset := 0, 0
	for _, raw := range out["buckets"].([]any) {
		b := raw.(map[string]any)
		key, count := b["key"].(string), int(b["count"].(float64))
		keys = append(keys, key)
		if count != want[key] {
			t.Fatalf("bucket %s = %d titles, want %d (%v)", key, count, want[key], out)
		}
		if wantLabel := map[bool]string{true: "…", false: key}[key == "~"]; b["label"] != wantLabel {
			t.Fatalf("bucket %s label = %v, want %q", key, b["label"], wantLabel)
		}
		// The bucket starts where the title-ascending listing reaches it.
		if jumpFixtureBuckets[all[offset]] != key {
			t.Fatalf("bucket %s starts at %q in the listing %q", key, all[offset], all)
		}
		sum += count
		offset += count
	}
	if !slices.Equal(keys, []string{"#", "A", "B", "C", "E", "O", "Q", "Z", "~"}) {
		t.Fatalf("bucket keys = %q", keys)
	}
	if sum != len(all) || int(out["total"].(float64)) != len(all) || listed != len(all) {
		t.Fatalf("bucket counts add to %d (total %v), listing has %d (total %d)", sum, out["total"], len(all), listed)
	}

	// The default sort and direction resolve as the listing's do.
	if status, plain := f.get(t, "/vela/v0/libraries/1/jump"); status != http.StatusOK || len(plain["buckets"].([]any)) != len(keys) {
		t.Fatalf("jump without sort = %d %v", status, plain)
	}
	// An empty library has no buckets.
	if status, empty := f.get(t, "/vela/v0/libraries/2/jump"); status != http.StatusOK || len(empty["buckets"].([]any)) != 0 || empty["total"] != float64(0) {
		t.Fatalf("empty library jump = %d %v", status, empty)
	}
	for _, query := range []string{
		"sort=added", "sort=title&direction=desc", "sort=title&query=brazil", "sort=title&genre=Drama",
		"sort=title&year=2001", "sort=title&played=false", "sort=title&from=B", "sort=title&cursor=x",
		"sort=title&limit=10", "sort=title&level=video", "sort=title&sort=title",
	} {
		if status, out := f.get(t, "/vela/v0/libraries/1/jump?"+query); status != http.StatusBadRequest || problemCode(out) != "unsupported_library_query" {
			t.Fatalf("jump?%s = %d %v, want 400 unsupported_library_query", query, status, out)
		}
	}
	if status, _ := f.get(t, "/vela/v0/libraries/9/jump"); status != http.StatusNotFound {
		t.Fatalf("unknown library jump = %d, want 404", status)
	}
	if status, _ := f.request(t, "/vela/v0/libraries/1/jump", ""); status != http.StatusUnauthorized {
		t.Fatalf("jump without a token = %d, want 401", status)
	}
}

// Viewers and libraries the tally cannot count get no buckets and still
// browse the library; the route keeps the listing's access checks.
func TestVelaLibraryJumpIndexRestricted(t *testing.T) {
	allowed := experience.LibraryPageExclusions{AvailabilityInSQL: true}
	for _, tc := range []struct {
		name   string
		viewer core.User
		ex     experience.LibraryPageExclusions
	}{
		{"rating-limited viewer", core.User{ID: 5, Username: "child", MaxContentRating: "PG-13"}, allowed},
		{"household genre exclusion", core.User{ID: 1, Username: "viewer", IsOwner: true}, experience.LibraryPageExclusions{AvailabilityInSQL: true, ExcludeGenres: []string{"Horror"}}},
		{"share rating limit", core.User{ID: 6, Username: "friend"}, experience.LibraryPageExclusions{AvailabilityInSQL: true, Movie: core.Filter{ExcludeContentRatings: []string{"NC-17"}}, Television: core.Filter{ExcludeContentRatings: []string{"NC-17"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newJumpFixture(t, tc.viewer, tc.ex, false)
			if status, out := f.get(t, "/vela/v0/libraries/1/jump?sort=title"); status != http.StatusOK || len(out["buckets"].([]any)) != 0 || out["total"] != float64(0) {
				t.Fatalf("jump = %d %v, want no buckets", status, out)
			}
			if status, out := f.get(t, "/vela/v0/libraries/1/items?sort=title"); status != http.StatusOK {
				t.Fatalf("items = %d %v", status, out)
			}
			// The listing starts at a bucket only where the index counts.
			if status, out := f.get(t, "/vela/v0/libraries/1/items?sort=title&from=B"); status != http.StatusBadRequest || problemCode(out) != "unsupported_library_query" {
				t.Fatalf("from = %d %v, want 400", status, out)
			}
		})
	}
	t.Run("rating-limited viewer on any library", func(t *testing.T) {
		f := newJumpFixture(t, core.User{ID: 5, Username: "child", MaxContentRating: "PG-13"}, allowed, false)
		// No library is looked up for this viewer, so an unknown one
		// answers no buckets too; the order is still checked.
		if status, out := f.get(t, "/vela/v0/libraries/999/jump"); status != http.StatusOK || len(out["buckets"].([]any)) != 0 {
			t.Fatalf("unknown library jump = %d %v, want no buckets", status, out)
		}
		for _, query := range []string{"sort=added", "direction=desc", "sort=title&direction=desc"} {
			if status, out := f.get(t, "/vela/v0/libraries/1/jump?"+query); status != http.StatusBadRequest || problemCode(out) != "unsupported_library_query" {
				t.Fatalf("jump?%s = %d %v, want 400", query, status, out)
			}
		}
	})
	t.Run("library the viewer cannot open", func(t *testing.T) {
		f := newJumpFixture(t, core.User{ID: 7, Username: "kid", AllowedLibraries: []core.LibraryID{2}}, allowed, false)
		for _, route := range []string{"jump", "items"} {
			if status, _ := f.get(t, "/vela/v0/libraries/1/"+route+"?sort=title"); status != http.StatusNotFound {
				t.Fatalf("%s on a library the viewer cannot open = %d, want 404", route, status)
			}
		}
	})
	t.Run("grant without a live refresh family", func(t *testing.T) {
		f := newJumpFixture(t, core.User{ID: 1, Username: "viewer", IsOwner: true}, allowed, true)
		itemsStatus, items := f.get(t, "/vela/v0/libraries/1/items?sort=title")
		status, jump := f.get(t, "/vela/v0/libraries/1/jump?sort=title")
		if itemsStatus == http.StatusOK || status != itemsStatus || problemCode(jump) != problemCode(items) {
			t.Fatalf("jump = %d %v, want the listing's refusal %d %v", status, jump, itemsStatus, items)
		}
	})
}

func TestVelaLibraryJumpIndexEmptyWhenNotCatalogueOrder(t *testing.T) {
	views := []frontend.View{
		{ID: "38", Name: "Books", Type: frontend.TypeMovie, PluginID: "books", KindKey: "book", Sorts: []string{"title"}},
		{ID: "1", Name: "Movies", Type: frontend.TypeMovie},
	}
	exp := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) { return views, nil },
		LibraryItemsFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, id string, q frontend.ItemQuery) (frontend.Page, error) {
			if q.Filter.FirstCharacter != "" || q.Limit == 1 {
				t.Fatalf("jump read library %s's listing: %+v", id, q)
			}
			return frontend.Page{}, nil
		},
	}
	f := mountJumpFixture(t, jumpIdentity{viewer: core.User{ID: 1, Username: "viewer", IsOwner: true}}, exp)
	// A plugin library, and an experience without tally counts.
	for _, id := range []string{"38", "1"} {
		status, out := f.get(t, "/vela/v0/libraries/"+id+"/jump?sort=title")
		if status != http.StatusOK || len(out["buckets"].([]any)) != 0 || out["total"] != float64(0) {
			t.Fatalf("library %s jump = %d %v, want no buckets", id, status, out)
		}
	}
	for _, id := range []string{"38", "1"} {
		if status, out := f.get(t, "/vela/v0/libraries/"+id+"/items?sort=title&from=B"); status != http.StatusBadRequest || problemCode(out) != "unsupported_library_query" {
			t.Fatalf("from on library %s = %d %v, want 400", id, status, out)
		}
	}
}

// scopedJumpExperience counts only library "1"; the others stand for
// collection and owned libraries, which the tally does not count.
type scopedJumpExperience struct{ frontendtest.Experience }

func (scopedJumpExperience) LibraryJumpCounts(_ context.Context, _ *frontend.Viewer, id string) ([]core.FacetValue, bool, error) {
	if id != "1" {
		return nil, false, nil
	}
	return []core.FacetValue{{Key: "B", Count: 1}}, true, nil
}

func (scopedJumpExperience) LibraryJumpScope(_ context.Context, _ *frontend.Viewer, id string) (bool, error) {
	return id == "1", nil
}

// The jump index and from agree: where one answers no buckets, the other
// refuses, before any listing read.
func TestVelaLibraryJumpScopeSharedWithFrom(t *testing.T) {
	views := []frontend.View{
		{ID: "1", Name: "Movies", Type: frontend.TypeMovie},
		{ID: "26", Name: "Franchise", Type: frontend.TypeMovie},
		{ID: "23", Name: "Radarr", Type: frontend.TypeMovie},
	}
	reads := map[string]int{}
	exp := scopedJumpExperience{frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) { return views, nil },
		LibraryItemsFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, id string, _ frontend.ItemQuery) (frontend.Page, error) {
			reads[id]++
			return frontend.Page{}, nil
		},
	}}
	f := mountJumpFixture(t, jumpIdentity{viewer: core.User{ID: 1, Username: "viewer", IsOwner: true}}, exp)
	for _, id := range []string{"26", "23"} {
		if status, out := f.get(t, "/vela/v0/libraries/"+id+"/jump"); status != http.StatusOK || len(out["buckets"].([]any)) != 0 {
			t.Fatalf("library %s jump = %d %v, want no buckets", id, status, out)
		}
		if status, out := f.get(t, "/vela/v0/libraries/"+id+"/items?sort=title&from=B"); status != http.StatusBadRequest || problemCode(out) != "unsupported_library_query" {
			t.Fatalf("library %s from = %d %v, want 400", id, status, out)
		}
		if reads[id] != 0 {
			t.Fatalf("library %s listing read before from was refused", id)
		}
	}
	if status, out := f.get(t, "/vela/v0/libraries/1/jump"); status != http.StatusOK || len(out["buckets"].([]any)) != 1 {
		t.Fatalf("counted library jump = %d %v", status, out)
	}
	if status, out := f.get(t, "/vela/v0/libraries/1/items?sort=title&from=B"); status != http.StatusOK || reads["1"] == 0 {
		t.Fatalf("counted library from = %d %v after %d reads", status, out, reads["1"])
	}
}

func TestVelaLibraryJumpCapability(t *testing.T) {
	i := &instance{host: frontend.Host{Identity: identityFake{}, Experience: frontendtest.Experience{}}}
	feature, _ := i.capabilitiesForLive(false)["features"].(object)["libraryJump"].(object)
	if feature["available"] != true {
		t.Fatalf("features.libraryJump = %v, want available", feature)
	}
}
