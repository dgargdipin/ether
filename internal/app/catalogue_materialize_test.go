package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

type demandCatalogueKind struct {
	catID        string
	catType      string
	tmdbID       int64
	calls        int
	fail         bool
	errMsg       string
	beforeGather func(context.Context) error
}

func (k *demandCatalogueKind) ID() string {
	catType, catID := k.catType, k.catID
	if catType == "" {
		catType = "movie"
	}
	if catID == "" {
		catID = "test"
	}
	return extend.PluginID("catalogue-test", plugins.StremioCatalogKey(plugins.StremioCat{Type: catType, ID: catID}))
}
func (*demandCatalogueKind) Describe() collections.KindDescribe                                   { return collections.KindDescribe{} }
func (*demandCatalogueKind) Validate(*collections.ValidationError, string, core.CollectionSource) {}
func (k *demandCatalogueKind) Gather(g *collections.Gather) {
	k.calls++
	if k.beforeGather != nil {
		if err := k.beforeGather(g.Ctx); err != nil {
			g.Fail(err)
			return
		}
	}
	if k.fail {
		msg := k.errMsg
		if msg == "" {
			msg = "upstream unavailable"
		}
		g.Fail(errors.New(msg))
		return
	}
	tmdbID := k.tmdbID
	if tmdbID == 0 {
		tmdbID = 101
	}
	mediaType := k.catType
	if mediaType == "" || mediaType == "movie" {
		mediaType = "movie"
	} else {
		mediaType = "show"
	}
	g.ResolveExternal("Test", []collections.ExternalRef{{TMDB: tmdbID, Type: mediaType}, {TMDB: tmdbID, Type: mediaType}}, 0)
}

func TestCatalogueMaterializationDemandCacheAndFailure(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(101), Type: core.TypeMovie, IDs: core.IDs{TMDB: 101}, Title: "Test", Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err = cat.UpsertDetailedTitle(ctx, title); err != nil {
		t.Fatal(err)
	}
	cols, err := collections.New(db, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	kind := &demandCatalogueKind{beforeGather: func(ctx context.Context) error {
		select {
		case <-started:
		default:
			close(started)
		}
		select {
		case <-release:
			return ctx.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	if err = cols.RegisterSourceKind(kind); err != nil {
		t.Fatal(err)
	}
	mgr, err := plugins.New(plugins.Deps{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	manifest := `{"id":"catalogue-test","name":"Test","version":"1.0.0","resources":["catalog"],"types":["movie"],"catalogs":[{"type":"movie","id":"test"}]}`
	if _, err = db.Exec(`INSERT INTO plugins_installed(id,name,version,manifest,installed_at,updated_at) VALUES('catalogue-test','Test','1.0.0',?,0,0)`, manifest); err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, catalog: cat, collections: cols, pluginsRT: &pluginRuntime{mgr: mgr}}
	a.wireCatalogueSources()
	t.Cleanup(a.Close)
	if kind.calls != 0 {
		t.Fatal("eager source work")
	}
	id := "stremio:catalogue-test:" + plugins.StremioCatalogKey(plugins.StremioCat{Type: "movie", ID: "test"})
	query := core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, LocalOnly: true, CatalogueSources: []string{id}}, Limit: 10}
	requestCtx, disconnect := context.WithCancel(ctx)
	defer disconnect()
	requestDone := make(chan error, 1)
	go func() {
		_, err := cat.Browse(requestCtx, query)
		requestDone <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("catalogue sync did not start")
	}
	disconnect()
	select {
	case err := <-requestDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("disconnected browse returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("disconnected browse kept waiting")
	}
	close(release)
	released = true
	for i := 0; i < 2; i++ {
		page, err := cat.Browse(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 1 || page.Total != 1 {
			t.Fatalf("materialized page: %+v", page)
		}
	}
	if kind.calls != 1 {
		t.Fatalf("cached source calls=%d", kind.calls)
	}
	kind.fail = true
	if _, err = db.Exec(`UPDATE libraries_catalogue_state SET refreshed=0 WHERE source_id=?`, id); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err = cat.Browse(ctx, query); err == nil {
			t.Fatal("upstream failure hidden")
		}
	}
	if kind.calls != 2 {
		t.Fatalf("failure retry was not throttled: %d", kind.calls)
	}
	var count int
	if err = db.QueryRow(`SELECT COUNT(*) FROM libraries_catalogue_members WHERE source_id=?`, id).Scan(&count); err != nil || count != 1 {
		t.Fatalf("old membership lost: %d %v", count, err)
	}
}

func TestCatalogueMaterializationIsolatesFailingSourceAndPersistsError(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	show := core.Title{Key: core.ShowKey(201), Type: core.TypeShow, IDs: core.IDs{TMDB: 201}, Title: "Good Show", Year: 2022, Released: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err = cat.UpsertDetailedTitle(ctx, show); err != nil {
		t.Fatal(err)
	}
	cols, err := collections.New(db, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	nextUp := &demandCatalogueKind{catType: "series", catID: "next-up", fail: true, errMsg: "Next Up gateway timeout"}
	topShows := &demandCatalogueKind{catType: "series", catID: "top-shows", tmdbID: 201}
	if err = cols.RegisterSourceKind(nextUp); err != nil {
		t.Fatal(err)
	}
	if err = cols.RegisterSourceKind(topShows); err != nil {
		t.Fatal(err)
	}
	mgr, err := plugins.New(plugins.Deps{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	manifest := `{"id":"catalogue-test","name":"MDBList","version":"1.0.0","resources":["catalog"],"types":["series"],"catalogs":[{"type":"series","id":"next-up","name":"Next Up"},{"type":"series","id":"top-shows","name":"Top Shows"}]}`
	if _, err = db.Exec(`INSERT INTO plugins_installed(id,name,version,manifest,installed_at,updated_at) VALUES('catalogue-test','MDBList','1.0.0',?,0,0)`, manifest); err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, catalog: cat, collections: cols, pluginsRT: &pluginRuntime{mgr: mgr}}
	a.wireCatalogueSources()
	t.Cleanup(a.Close)

	nextUpID := "stremio:catalogue-test:" + plugins.StremioCatalogKey(plugins.StremioCat{Type: "series", ID: "next-up"})
	topShowsID := "stremio:catalogue-test:" + plugins.StremioCatalogKey(plugins.StremioCat{Type: "series", ID: "top-shows"})

	page, err := cat.Browse(ctx, core.BrowseQuery{
		Filter: core.Filter{Type: core.TypeShow, LocalOnly: true, CatalogueSources: []string{nextUpID, topShowsID}},
		Limit:  10,
	})
	if err != nil {
		t.Fatalf("failing Next Up list blocked sibling list import: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Key != core.ShowKey(201) {
		t.Fatalf("expected sibling list items, got %+v", page)
	}

	var nextUpErr string
	if err = db.QueryRow(`SELECT last_error FROM libraries_catalogue_state WHERE source_id=?`, nextUpID).Scan(&nextUpErr); err != nil {
		t.Fatalf("missing Next Up state row: %v", err)
	}
	if !strings.Contains(nextUpErr, "Next Up gateway timeout") {
		t.Fatalf("expected per-list error persisted, got %q", nextUpErr)
	}
	var topCount int
	var topErr string
	if err = db.QueryRow(`SELECT item_count, last_error FROM libraries_catalogue_state WHERE source_id=?`, topShowsID).Scan(&topCount, &topErr); err != nil {
		t.Fatalf("missing Top Shows state row: %v", err)
	}
	if topCount != 1 || topErr != "" {
		t.Fatalf("unexpected Top Shows state: count=%d err=%q", topCount, topErr)
	}

	// Manual force sync retries even within the 60s failure throttle window.
	nextUp.fail = false
	nextUp.tmdbID = 201
	if _, err = db.Exec(`UPDATE libraries_catalogue_state SET refreshed=0 WHERE source_id=?`, nextUpID); err != nil {
		t.Fatal(err)
	}
	if err = cat.BrowseSourceLibrary(withForceCatalogueSync(ctx), []string{nextUpID}); err != nil {
		t.Fatalf("manual force sync failed: %v", err)
	}
	if err = db.QueryRow(`SELECT item_count, last_error FROM libraries_catalogue_state WHERE source_id=?`, nextUpID).Scan(&topCount, &nextUpErr); err != nil {
		t.Fatal(err)
	}
	if topCount != 1 || nextUpErr != "" {
		t.Fatalf("expected recovered Next Up state count=1 err='', got count=%d err=%q", topCount, nextUpErr)
	}
}

func TestLibraryListSourceCreationAndRefresh(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	selected := core.MovieKey(101)
	for _, key := range []core.RatingKey{selected, core.MovieKey(102)} {
		title := core.Title{Key: key, Type: core.TypeMovie, Title: key.String(), Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
		if err := cat.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	cols, err := collections.New(db, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	libs, err := libraries.New(ctx, db, libraries.Options{})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, cfg: cfg, catalog: cat, collections: cols, libraries: libs}
	a.wireCatalogueSources()
	t.Cleanup(a.Close)
	handler := (&librariesConsole{app: a}).handler()
	call := func(method, path string, body any, status int) []byte {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, path, bytes.NewReader(raw)))
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	list := func(path string) map[string]catalogueSource {
		t.Helper()
		var wire struct{ Sources []catalogueSource }
		if err := json.Unmarshal(call("GET", path, nil, 200), &wire); err != nil {
			t.Fatal(err)
		}
		result := map[string]catalogueSource{}
		for _, source := range wire.Sources {
			result[source.ID] = source
		}
		return result
	}
	offered := list("/catalogue-sources?picker=true")
	for _, id := range []string{"tmdb-movies", "tmdb-tv", "tvdb", "manual", "collection", "titles", "traktList", "tmdbDiscover"} {
		if _, ok := offered[id]; !ok {
			t.Errorf("missing source %q", id)
		}
	}
	bad := `list:movie:{"kind":"tmdbNetwork","id":49}`
	call("POST", "/", map[string]any{"name": "Wrong media", "mediaType": "movie", "sources": []string{bad}}, 400)
	source := fmt.Sprintf(`list:movie:{"kind":"titles","keys":[%q]}`, selected.String())
	var lib core.Library
	body := call("POST", "/", map[string]any{"name": "Handpicked", "mediaType": "movie", "sources": []string{source}}, 201)
	if err := json.Unmarshal(body, &lib); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(lib.Sources, []string{source}) {
		t.Fatalf("saved sources = %v", lib.Sources)
	}
	checkTitles := func(ids []string, want ...core.RatingKey) {
		t.Helper()
		page, err := cat.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, CatalogueSources: ids, LocalOnly: true}, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		var keys []core.RatingKey
		for _, title := range page.Items {
			keys = append(keys, title.Key)
		}
		if !slices.Equal(keys, want) {
			t.Fatalf("catalogue membership = %v, want %v", keys, want)
		}
	}
	checkTitles(lib.Sources)
	a.refreshDueCatalogueSources(ctx)
	checkTitles(lib.Sources, selected)
	saved := list("/catalogue-sources")[source]
	if saved.Parameters == nil || saved.Parameters.Kind != "titles" || saved.ItemCount == nil || *saved.ItemCount != 1 {
		t.Fatalf("saved source registry entry = %#v", saved)
	}
	call("POST", fmt.Sprintf("/%d/sync", lib.ID), nil, 202)
	checkTitles(lib.Sources, selected)
}
