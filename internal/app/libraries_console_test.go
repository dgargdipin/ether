package app

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/sessions"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

func TestLibrariesConsoleCRUDAndFilterBrowse(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := context.Background()
	for _, title := range []core.Title{
		{Key: core.MovieKey(101), Type: core.TypeMovie, Title: "Alpha Drama", Year: 2001, Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC), HomeReleased: time.Date(2001, 6, 1, 0, 0, 0, 0, time.UTC), Genres: []string{"Drama"}},
		{Key: core.MovieKey(102), Type: core.TypeMovie, Title: "Beta Laughs", Year: 2002, Released: time.Date(2002, 1, 1, 0, 0, 0, 0, time.UTC), HomeReleased: time.Date(2002, 6, 1, 0, 0, 0, 0, time.UTC), Genres: []string{"Comedy"}},
	} {
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	c := &librariesConsole{app: a}
	h := c.handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// Built-ins are seeded and listed.
	w := call("POST", "/list", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"key":"movies"`) {
		t.Fatalf("list %d %s", w.Code, w.Body)
	}

	// New filter libraries are published to fitting apps by default when present is omitted.
	w = call("POST", "/", `{"name":"Dramas","mediaType":"movie","rules":[{"action":"show","mediaType":"movie","match":"all","rules":[{"field":"genre","op":"in","value":["Drama"]}]}],"visibilityDefault":"hide"}`)
	if w.Code != 201 {
		t.Fatalf("create %d %s", w.Code, w.Body)
	}
	var lib libraryDTO
	if err := json.Unmarshal(w.Body.Bytes(), &lib); err != nil {
		t.Fatal(err)
	}
	if lib.Source != core.LibraryCatalog || lib.Present.Vela == nil || lib.Present.Plex == nil || lib.Present.MediaBrowser == nil ||
		lib.Present.Stremio == nil || lib.Present.Xtream == nil || lib.Present.Silo == nil {
		t.Fatalf("new filter library must default to all fitting apps: %+v", lib.Present)
	}
	id := strconv.FormatInt(int64(lib.ID), 10)

	// Browsing it shows only the filtered set.
	w = call("POST", "/"+id+"/items", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Alpha Drama") || strings.Contains(w.Body.String(), "Beta Laughs") {
		t.Fatalf("filter browse %d %s", w.Code, w.Body)
	}

	// Rename + hide + show-in-apps (Vela + Plex) through PATCH; reject invalid Vela type.
	if bad := call("PATCH", "/"+id, `{"present":{"vela":{"type":"bad"}}}`); bad.Code != 400 {
		t.Fatalf("invalid vela type = %d %s, want 400", bad.Code, bad.Body)
	}
	w = call("PATCH", "/"+id, `{"name":"Serious films","hidden":true,"present":{"vela":{"type":"movies"},"plex":{"base":"movie"}}}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Serious films") || !strings.Contains(w.Body.String(), `"hidden":true`) || !strings.Contains(w.Body.String(), `"vela":{"type":"movies"}`) {
		t.Fatalf("patch %d %s", w.Code, w.Body)
	}

	// The saved filter can be replaced under the same id.
	if w := call("PATCH", "/"+id, `{"rules":[],"visibilityDefault":"show"}`); w.Code != 200 {
		t.Fatalf("filter patch %d %s", w.Code, w.Body)
	}

	// Both preseeded and owner-created libraries can be deleted.
	if w := call("DELETE", "/1", ""); w.Code != 204 {
		t.Fatalf("builtin delete %d", w.Code)
	}
	if w := call("DELETE", "/"+id, ""); w.Code != 204 {
		t.Fatalf("delete %d %s", w.Code, w.Body)
	}
	if w := call("POST", "/"+id, ""); w.Code != 404 {
		t.Fatalf("get deleted %d", w.Code)
	}
}

func TestLibrariesConsoleCollectionSource(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := context.Background()
	for _, title := range []core.Title{
		{Key: core.MovieKey(201), Type: core.TypeMovie, Title: "Listed Film", Year: 2005, Released: time.Date(2005, 1, 1, 0, 0, 0, 0, time.UTC), HomeReleased: time.Date(2005, 6, 1, 0, 0, 0, 0, time.UTC)},
		{Key: core.MovieKey(202), Type: core.TypeMovie, Title: "Unlisted Film", Year: 2006, Released: time.Date(2006, 1, 1, 0, 0, 0, 0, time.UTC), HomeReleased: time.Date(2006, 6, 1, 0, 0, 0, 0, time.UTC)},
	} {
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	// Persist a collection whose members are exactly the listed film.
	now := time.Now().UTC()
	for _, stmt := range []string{
		`INSERT INTO collections_specs(id,slug,builtin,owner_user_id,spec_json,created_at,updated_at,last_built_at,build_hash,changed_at)
		 VALUES(31,'',0,0,'{}',?,?,?,'built',?)`,
		`INSERT INTO collections_members(spec_id,pos,key,shared) VALUES(31,0,?,1)`,
	} {
		args := []any{now.Unix(), now.Unix(), now.Unix(), now.Unix()}
		if strings.Contains(stmt, "collections_members") {
			args = []any{int64(core.MovieKey(201))}
		}
		if _, err := a.db.ExecContext(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}

	c := &librariesConsole{app: a}
	h := c.handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	w := call("POST", "/collection-sources", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"id":31`) || !strings.Contains(w.Body.String(), `"mediaTypes":["movie"]`) || !strings.Contains(w.Body.String(), `"kinds":[`) {
		t.Fatalf("collection sources %d %s", w.Code, w.Body)
	}
	if bad := call("POST", "/", `{"name":"Bad metadata","collectionId":31,"mediaType":"movie","metadataSource":"unknown"}`); bad.Code != 400 || !strings.Contains(bad.Body.String(), "invalid_metadata_source") {
		t.Fatalf("expected invalid_metadata_source, got %d %s", bad.Code, bad.Body)
	}

	w = call("POST", "/", `{"name":"MDBList picks","collectionId":31,"mediaType":"movie"}`)
	if w.Code != 201 {
		t.Fatalf("create %d %s", w.Code, w.Body)
	}
	var lib libraryDTO
	if err := json.Unmarshal(w.Body.Bytes(), &lib); err != nil {
		t.Fatal(err)
	}
	if lib.Source != core.LibraryCollection || lib.CollectionID != 31 || lib.MediaType != core.TypeMovie {
		t.Fatalf("created library = %+v", lib)
	}
	if lib.Present.Vela == nil || lib.Present.Plex == nil || lib.Present.MediaBrowser == nil ||
		lib.Present.Stremio == nil || lib.Present.Xtream == nil || lib.Present.Silo == nil {
		t.Fatalf("new collection library must default to all fitting apps: %+v", lib.Present)
	}
	id := strconv.FormatInt(int64(lib.ID), 10)
	w = call("POST", "/"+id+"/items", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Listed Film") || strings.Contains(w.Body.String(), "Unlisted Film") {
		t.Fatalf("collection browse %d %s", w.Code, w.Body)
	}

	// Deleting the collection leaves the library empty, never a 500.
	if _, err := a.db.ExecContext(ctx, `DELETE FROM collections_members WHERE spec_id=31`); err != nil {
		t.Fatal(err)
	}
	if empty := call("POST", "/", `{"name":"Empty movie library","collectionId":31,"mediaType":"movie"}`); empty.Code != 201 {
		t.Fatalf("create from empty movie collection: %d %s", empty.Code, empty.Body)
	}
	if _, err := a.db.ExecContext(ctx, `DELETE FROM collections_specs WHERE id=31`); err != nil {
		t.Fatal(err)
	}
	w = call("POST", "/"+id+"/items", "")
	if w.Code != 200 || strings.Contains(w.Body.String(), "Listed Film") {
		t.Fatalf("deleted collection browse %d %s", w.Code, w.Body)
	}
	if w = call("POST", "/"+id, ""); w.Code != 200 {
		t.Fatalf("deleted collection decorate %d %s", w.Code, w.Body)
	}
}

func TestLibrariesConsolePluginCollectionSource(t *testing.T) {
	a := setupTestAppWith(t, true, Options{fixtureDisablePluginWriteChunkBudget: true})
	ctx := t.Context()
	decl := plugins.MediaKindMeta{
		Key: "book", Label: "Books", Media: "book",
		Library: plugins.KindLibraryDecl{Name: "Books"},
		Levels:  []plugins.KindLevel{{Key: "book", Label: "Book", Playable: true}},
		Fields:  []plugins.KindField{{Key: "contentRating", Type: "string", Label: "Rating", Indexed: true}},
		Sync:    plugins.KindSyncDecl{Mode: plugins.KindSyncPush},
	}
	const plugin = "ether.collection-test"
	root := t.TempDir()
	if _, err := a.pluginsRT.kindCatalog.RegisterHostKind(ctx, adapters.HostKind{
		PluginID: plugin, Kind: decl, Root: func() string { return root },
		Resolve: func(context.Context, core.KindItem) ([]core.PlayableSource, error) {
			return nil, core.ErrNotAvailable
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, plugin, decl.Key, []core.KindItem{
		{ID: "picked", Level: "book", Title: "Listed Book", Playable: true, Fields: map[string]json.RawMessage{"contentRating": json.RawMessage(`"PG"`)}},
		{ID: "other", Level: "book", Title: "Unlisted Book", Playable: true},
	}); err != nil {
		t.Fatal(err)
	}
	kind := core.PluginMediaType(plugin, decl.Key)
	spec, err := a.collections.CreateSpec(ctx, core.CollectionSpec{
		Name: "Books to read", MediaType: string(kind),
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{
			string(core.NewItemRef(plugin, decl.Key, "picked")),
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := (&librariesConsole{app: a}).handler()
	call := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		return w
	}
	registry := call("/collection-sources", "")
	if registry.Code != 200 || !strings.Contains(registry.Body.String(), `"mediaTypes":["`+string(kind)+`"]`) {
		t.Fatalf("collection sources %d %s", registry.Code, registry.Body)
	}
	created := call("/", `{"name":"Reading room","collectionId":`+spec.ID+`,"mediaType":"`+string(kind)+`"}`)
	var lib libraryDTO
	if created.Code != 201 || json.Unmarshal(created.Body.Bytes(), &lib) != nil || !lib.IsPluginBacked() {
		t.Fatalf("create %d %s", created.Code, created.Body)
	}
	browse := call("/"+strconv.FormatInt(int64(lib.ID), 10)+"/items", "")
	if browse.Code != 200 || !strings.Contains(browse.Body.String(), "Listed Book") || strings.Contains(browse.Body.String(), "Unlisted Book") {
		t.Fatalf("collection browse %d %s", browse.Code, browse.Body)
	}
	if err := a.libraries.SetRules(ctx, lib.ID, nil, "hide"); err != nil {
		t.Fatal(err)
	}
	hidden, err := a.libraries.Get(ctx, lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	kc := a.pluginsRT.kindCatalog
	browsePage, err := kc.Browse(ctx, hidden, frontend.ItemQuery{}, "", 10)
	if err != nil || len(browsePage.Items) != 0 {
		t.Fatalf("hidden collection browse = %+v, %v", browsePage, err)
	}
	hits, err := kc.Search(ctx, hidden, "Listed Book", frontend.ItemQuery{}, 10)
	if err != nil || len(hits) != 0 {
		t.Fatalf("hidden collection search = %+v, %v", hits, err)
	}
	parts, err := a.pluginsRT.pluginitems.SaveParts(ctx, core.NewItemRef(plugin, decl.Key, "picked"),
		[]core.KindItemPart{{Name: "Part one"}, {Name: "Part two"}}, "fixture")
	if err != nil || len(parts) != 2 {
		t.Fatalf("part fixture: %+v, %v", parts, err)
	}
	pickedParts, err := a.collections.CreateSpec(ctx, core.CollectionSpec{
		Name: "Picked parts", MediaType: string(kind),
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{parts[0].Key.String(), parts[1].Key.String()}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	built, _, err := a.collections.SavedBuild(ctx, pickedParts.ID)
	if err != nil || len(built) != 2 || built[0].Key == built[1].Key ||
		(built[0].Key != parts[0].Key && built[1].Key != parts[0].Key) ||
		(built[0].Key != parts[1].Key && built[1].Key != parts[1].Key) {
		t.Fatalf("saved parts = %+v, %v", built, err)
	}

	createdParts := call("/", `{"name":"Parts room","collectionId":`+pickedParts.ID+`,"mediaType":"`+string(kind)+`"}`)
	var partsDTO libraryDTO
	if createdParts.Code != 201 || json.Unmarshal(createdParts.Body.Bytes(), &partsDTO) != nil {
		t.Fatalf("create parts library %d %s", createdParts.Code, createdParts.Body)
	}
	partsLib, err := a.libraries.Get(ctx, partsDTO.ID)
	if err != nil {
		t.Fatal(err)
	}
	if count, err := kc.Count(ctx, partsLib); err != nil || count != 2 {
		t.Fatalf("parts-only count = %d, %v", count, err)
	}
	if rated, err := kc.HasRatedItems(ctx, partsLib, "PG"); err != nil || !rated {
		t.Fatalf("parts-only rating presence = %v, %v", rated, err)
	}
	partsQuery := frontend.ItemQuery{Filter: core.Filter{TabFallback: "show"}}
	if visible, err := kc.Browse(ctx, partsLib, partsQuery, "", 2); err != nil || len(visible.Items) != 2 {
		t.Fatalf("visible tab parts = %+v, %v", visible, err)
	}
	descQuery := frontend.ItemQuery{Sort: core.SortTitle, Desc: true}
	firstPart, err := kc.Browse(ctx, partsLib, descQuery, "", 1)
	if err != nil || len(firstPart.Items) != 1 || firstPart.Items[0].Key != parts[1].Key || firstPart.NextCursor == "" {
		t.Fatalf("first descending part = %+v, %v", firstPart, err)
	}
	descending, err := kc.Browse(ctx, partsLib, descQuery, firstPart.NextCursor, 1)
	if err != nil || len(descending.Items) != 1 || descending.Items[0].Key != parts[0].Key {
		t.Fatalf("part title seek = %+v, %v", descending, err)
	}

	partsQuery.Filter.TabFallback = "hide"
	if hidden, err := kc.Browse(ctx, partsLib, partsQuery, "", 2); err != nil || len(hidden.Items) != 0 {
		t.Fatalf("hidden tab parts = %+v, %v", hidden, err)
	}

	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, plugin, decl.Key, []core.KindItem{
		{ID: "hidden-parent", Title: "Hidden parent", Level: "book", Rating: 1, Playable: true},
		{ID: "shown-parent", Title: "Shown parent", Level: "book", Rating: 9, Playable: true},
		{ID: "ordinary-z", Title: "Zed", Level: "book", Rating: 9, Playable: true},
	}); err != nil {
		t.Fatal(err)
	}
	keys := []string{string(core.NewItemRef(plugin, decl.Key, "ordinary-z"))}
	for i, parent := range []string{"hidden-parent", "shown-parent"} {
		batch := make([]core.KindItemPart, 20)
		for n := range batch {
			batch[n].Name = fmt.Sprintf("%s part %02d", []string{"Alpha", "Beta"}[i], n)
		}
		saved, err := a.pluginsRT.pluginitems.SaveParts(ctx, core.NewItemRef(plugin, decl.Key, parent), batch, "fixture")
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range saved {
			keys = append(keys, part.Key.String())
		}
	}
	combined, err := a.collections.CreateSpec(ctx, core.CollectionSpec{Name: "Mixed parts", MediaType: string(kind),
		Sources: []core.CollectionSource{{Kind: "titles", Keys: keys}}})
	if err != nil {
		t.Fatal(err)
	}
	var combinedDTO libraryDTO
	got := call("/", `{"name":"Mixed part room","collectionId":`+combined.ID+`,"mediaType":"`+string(kind)+`"}`)
	if got.Code != 201 || json.Unmarshal(got.Body.Bytes(), &combinedDTO) != nil {
		t.Fatalf("create mixed parts %d %s", got.Code, got.Body)
	}
	combinedLib, err := a.libraries.Get(ctx, combinedDTO.ID)
	if err != nil {
		t.Fatal(err)
	}
	unfiltered, err := kc.Browse(ctx, combinedLib, frontend.ItemQuery{Sort: core.SortTitle}, "", 20)
	if err != nil || len(unfiltered.Items) != 20 || unfiltered.Items[19].Title != "Alpha part 19" {
		t.Fatalf("unfiltered first 20 parts = %+v, %v", unfiltered, err)
	}
	tab := frontend.ItemQuery{Sort: core.SortTitle, Filter: core.Filter{TabFallback: "hide", TabRules: []core.LibraryExclusion{{
		MediaType: "mixed", Action: "show", Match: "all", Rules: []core.CollectionRule{{Field: "rating", Op: "gte", Value: json.RawMessage("9")}},
	}}}}
	visible, err := kc.Browse(ctx, combinedLib, tab, "", 20)
	if err != nil || len(visible.Items) != 20 || visible.Items[0].Title != "Beta part 00" || visible.NextCursor == "" {
		t.Fatalf("hidden first 20 parts = %+v, %v", visible, err)
	}
	last, err := kc.Browse(ctx, combinedLib, tab, visible.NextCursor, 20)
	if err != nil || len(last.Items) != 1 || last.Items[0].Title != "Zed" {
		t.Fatalf("mixed title order tail = %+v, %v", last, err)
	}

}

func TestLibrariesConsolePluginItemMatchPinClear(t *testing.T) {
	a := setupTestAppWith(t, true, Options{fixtureDisablePluginWriteChunkBudget: true})
	ctx := t.Context()
	lib, err := a.libraries.UpsertPluginLibrary(ctx, "demo", "book", libraries.PluginLibraryDecl{Name: "Books"})
	if err != nil {
		t.Fatal(err)
	}
	c := &librariesConsole{app: a}
	items, _, err := c.services()
	if err != nil {
		t.Fatal(err)
	}
	decl := plugins.MediaKindMeta{
		Key: "book", Label: "Books",
		Library: plugins.KindLibraryDecl{Name: "Books"},
		Levels:  []plugins.KindLevel{{Key: "book", Label: "Book", Playable: true}},
		Fields: []plugins.KindField{
			{Key: "author", Type: "string", Label: "Author", Indexed: true},
		},
		Browse: plugins.KindBrowseDecl{Facets: []string{"author"}, Search: true},
		Sync:   plugins.KindSyncDecl{Mode: plugins.KindSyncPush},
	}
	if _, err := items.UpsertKind(ctx, "demo", lib.ID, decl, false); err != nil {
		t.Fatal(err)
	}
	if _, err := items.UpsertItems(ctx, "demo", "book", []core.KindItem{{
		ID: "b1", Level: "book", Title: "Dune", Playable: true,
		Fields: map[string]json.RawMessage{"author": json.RawMessage(`"Herbert"`)},
	}}); err != nil {
		t.Fatal(err)
	}
	ref := string(core.NewItemRef("demo", "book", "b1"))
	base := "/" + strconv.FormatInt(int64(lib.ID), 10)
	h := c.handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := call("POST", base+"/items", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "Dune") {
		t.Fatalf("items %d %s", w.Code, w.Body)
	}
	if w := call("GET", base+"/facets/author", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "Herbert") {
		t.Fatalf("facets %d %s", w.Code, w.Body)
	}
	if w := call("PUT", base+"/item/"+ref+"/match", `{"candidateRef":"file-dune-epub"}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"chosen":true`) {
		t.Fatalf("pin %d %s", w.Code, w.Body)
	}
	if w := call("DELETE", base+"/item/"+ref+"/match", ""); w.Code != 200 || strings.Contains(w.Body.String(), "file-dune-epub") {
		t.Fatalf("clear %d %s", w.Code, w.Body)
	}
	// Owner deletion removes publication, while explicit restoration keeps items.
	if w := call("DELETE", base, ""); w.Code != 204 {
		t.Fatalf("plugin delete %d", w.Code)
	}
	if _, err := a.libraries.UpsertPluginLibrary(ctx, "demo", "book", libraries.PluginLibraryDecl{Name: "Books"}); err != libraries.ErrDeleted {
		t.Fatalf("automatic resurrection: %v", err)
	}
	if _, err := a.libraries.RestorePluginLibrary(ctx, "demo", "book", libraries.PluginLibraryDecl{Name: "Books"}); err != nil {
		t.Fatal(err)
	}
	if w := call("POST", base+"/items", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "Dune") {
		t.Fatalf("restored items: %d %s", w.Code, w.Body)
	}
	// Cache view is available for plugin libraries only.
	if w := call("GET", base+"/cache", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"maxBytes":0`) {
		t.Fatalf("cache %d %s", w.Code, w.Body)
	}
	if w := call("GET", "/1/cache", ""); w.Code != 404 {
		t.Fatalf("builtin cache %d", w.Code)
	}
	_ = pluginitems.DefaultMatchThreshold
}

type fakeBookMatchRuntime struct {
	resolveCalls    int
	matchCalls      int
	matchCandidates int
}

func (f *fakeBookMatchRuntime) Call(_ context.Context, req plugins.Request) (plugins.Response, error) {
	switch req.Path {
	case "/ether/v1/kinds/books/resolve":
		f.resolveCalls++
		return plugins.Response{
			Status: 200,
			Body: json.RawMessage(`{"sources":[{
				"id":"nzb-dune-epub",
				"pattern":"release",
				"label":"Dune - Frank Herbert.epub",
				"mime":"application/epub+zip",
				"size":2400000,
				"release":{
					"nzbUrl":"https://indexer.example/nzb/dune-epub",
					"candidate":{"nzbUrl":"https://indexer.example/nzb/dune-epub","title":"Dune - Frank Herbert.epub","size":2400000}
				}
			}]}`),
		}, nil
	case "/ether/v1/kinds/books/match":
		f.matchCalls++
		var body struct {
			Candidates []core.SourceCandidate `json:"candidates"`
		}
		_ = json.Unmarshal(req.Body, &body)
		f.matchCandidates = len(body.Candidates)
		matches := make([]core.KindMatchScore, 0, len(body.Candidates))
		for _, cand := range body.Candidates {
			ref := cand.NZBURL
			if ref == "" {
				ref = cand.Title
			}
			matches = append(matches, core.KindMatchScore{
				CandidateRef: ref,
				Score:        0.95,
				Reasons:      []string{"title and epub format match"},
			})
		}
		raw, _ := json.Marshal(map[string]any{"matches": matches})
		return plugins.Response{Status: 200, Body: raw}, nil
	default:
		return plugins.Response{Status: 200, Body: json.RawMessage(`{"status":"ok"}`)}, nil
	}
}

func (f *fakeBookMatchRuntime) Close() error { return nil }

func TestLibrariesConsoleBookMatchRunsResolverAndFeedsMatcher(t *testing.T) {
	a := setupTestAppWith(t, true, Options{fixtureDisablePluginWriteChunkBudget: true})
	ctx := context.Background()
	rt := &fakeBookMatchRuntime{}
	a.pluginsRT.mgr.RegisterRuntime("hosted", func(plugins.Installed) (plugins.Runtime, error) {
		return rt, nil
	})
	rawMan, err := json.Marshal(map[string]any{
		"id":      "ether.books.test",
		"version": "1.0.5",
		"name":    "Books",
		"ether": map[string]any{
			"protocol":     1,
			"kind":         "content",
			"summary":      "Test book plugin",
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": []string{"catalog_provider", "kind_resolver", "matcher"},
			"contributes": map[string]any{
				"mediaKinds": []map[string]any{{
					"key":     "books",
					"label":   "Books",
					"media":   "book",
					"library": map[string]any{"name": "Books"},
					"levels":  []map[string]any{{"key": "book", "label": "Book", "playable": true}},
					"sync":    map[string]any{"mode": "push"},
				}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	prev, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{
		Kind:     "studio",
		Manifest: rawMan,
		Files:    map[string][]byte{"dist/plugin.js": []byte(`function handle(req) { return { status: 200, body: { status: "ok" } }; }`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.mgr.Install(ctx, prev, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	lib, err := a.libraries.UpsertPluginLibrary(ctx, "ether.books.test", "books", libraries.PluginLibraryDecl{Name: "Books"})
	if err != nil {
		t.Fatal(err)
	}
	c := &librariesConsole{app: a}
	items, _, err := c.services()
	if err != nil {
		t.Fatal(err)
	}
	decl := plugins.MediaKindMeta{
		Key: "books", Label: "Books", Media: "book",
		Library: plugins.KindLibraryDecl{Name: "Books"},
		Levels:  []plugins.KindLevel{{Key: "book", Label: "Book", Playable: true}},
		Sync:    plugins.KindSyncDecl{Mode: plugins.KindSyncPush},
	}
	if _, err := items.UpsertKind(ctx, "ether.books.test", lib.ID, decl, false); err != nil {
		t.Fatal(err)
	}
	if _, err := items.UpsertItems(ctx, "ether.books.test", "books", []core.KindItem{{
		ID: "ol-OL893414W", Level: "book", Title: "Dune", Playable: true,
	}}); err != nil {
		t.Fatal(err)
	}

	ref := string(core.NewItemRef("ether.books.test", "books", "ol-OL893414W"))
	req := httptest.NewRequest(http.MethodPost, "/"+strconv.FormatInt(int64(lib.ID), 10)+"/item/"+ref+"/match", nil)
	rec := httptest.NewRecorder()
	c.handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /match = (%d) %s", rec.Code, rec.Body.String())
	}
	if rt.resolveCalls != 1 {
		t.Fatalf("resolveCalls = %d, want 1", rt.resolveCalls)
	}
	if rt.matchCalls != 1 || rt.matchCandidates != 1 {
		t.Fatalf("matchCalls=%d matchCandidates=%d, want 1/1", rt.matchCalls, rt.matchCandidates)
	}
	if !strings.Contains(rec.Body.String(), `"candidateRef":"https://indexer.example/nzb/dune-epub"`) || !strings.Contains(rec.Body.String(), `"score":0.95`) {
		t.Fatalf("unexpected match response: %s", rec.Body.String())
	}
}

// This exercises the durable declaration, policy cache and already-running
// protocol experiences together; deleting a section never deletes shared data.
func TestLibraryDeletionProtocolLifecycle(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := context.Background()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(991), Type: core.TypeMovie, Title: "Kept", Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	if err := a.state.Scrobble(ctx, owner.ID, title.Key); err != nil {
		t.Fatal(err)
	}
	before, err := a.state.Get(ctx, owner.ID, title.Key)
	if err != nil {
		t.Fatal(err)
	}
	experiences := map[core.Protocol]frontend.Experience{}
	var dvrIDs []string // Ether's own recordings libraries, deleted with the rest
	for _, protocol := range []core.Protocol{"plex", "jellyfin", "emby", "stremio", "silo", "vela", "xtream", "dlna", "webdav", "m3u"} {
		exp, err := a.newSurfaceExperience(protocol)
		if err != nil {
			t.Fatal(err)
		}
		experiences[protocol] = exp
		views, err := exp.Views(ctx, owner)
		if protocol == "plex" {
			for _, v := range views {
				if v.PluginID == dvrLibraryPlugin {
					dvrIDs = append(dvrIDs, strconv.FormatInt(int64(v.LibraryID), 10))
				}
			}
		}
		views = withoutDVRViews(views)
		if err != nil || len(views) != 2 {
			t.Fatalf("%s seed views: %+v %v", protocol, views, err)
		}
	}
	srv := plex.NewServer(plex.Deps{Host: frontend.Host{Experience: experiences["plex"], Sessions: sessions.NewLocalRuntime(sessions.LocalRuntimeDeps{})}, DisableEnrichment: true})
	defer srv.Close()
	if err := a.libraries.SetRules(ctx, 1, nil, "hide"); err != nil {
		t.Fatal(err)
	}
	if err := a.refreshLibraryPolicies(ctx); err != nil {
		t.Fatal(err)
	}
	h := (&librariesConsole{app: a}).handler()
	for _, id := range append([]string{"1", "2"}, dvrIDs...) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("DELETE", "/"+id, nil))
		if w.Code != 204 {
			t.Fatalf("delete %s: %d %s", id, w.Code, w.Body)
		}
	}
	if len(srv.LibrarySections()) != 0 {
		t.Fatal("Plex retained phantom sections")
	}
	for protocol, exp := range experiences {
		views, err := exp.Views(ctx, owner)
		views = withoutDVRViews(views)
		if err != nil || len(views) != 0 {
			t.Fatalf("%s deleted views: %+v %v", protocol, views, err)
		}
		if _, err := exp.LibraryItems(ctx, owner, core.Device{}, "1", frontend.ItemQuery{}); err == nil {
			t.Fatalf("%s retained deleted route", protocol)
		}
		rows, err := exp.Rows(ctx, frontend.RowRequest{Viewer: owner, Device: core.Device{ID: "lifecycle"}, Placement: frontend.PlacementHome, Limit: 10})
		if err != nil {
			t.Fatalf("%s empty Home: %v", protocol, err)
		}
		for _, row := range rows {
			if len(row.Items) > 0 || len(row.Entries) > 0 {
				t.Fatalf("%s empty Home has titles: %+v", protocol, row)
			}
		}
	}
	if _, err := a.catalog.StoredTitle(ctx, title.Key); err != nil {
		t.Fatalf("media lost: %v", err)
	}
	after, err := a.state.Get(ctx, owner.ID, title.Key)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("history changed: %+v %+v %v", before, after, err)
	}
	var present core.Presentations
	if err := json.Unmarshal([]byte(`{"plex":{"base":"movie"}}`), &present); err != nil {
		t.Fatal(err)
	}
	lib, err := a.libraries.Create(ctx, "New films", core.TypeMovie, nil, "show", present)
	if err != nil || lib.ID <= 2 {
		t.Fatalf("recreation: %+v %v", lib, err)
	}
	page, err := experiences["plex"].LibraryItems(ctx, owner, core.Device{}, strconv.Itoa(int(lib.ID)), frontend.ItemQuery{Limit: 10})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("recreated library inherits deleted policy: %+v %v", page, err)
	}
	if velaViews, err := experiences["vela"].Views(ctx, owner); err != nil || len(velaViews) != 0 {
		t.Fatalf("plex-only library leaked into Vela: %+v %v", velaViews, err)
	}
	if sections := srv.LibrarySections(); len(sections) != 1 || sections[0].ID != int(lib.ID) {
		t.Fatalf("recreated sections: %+v", sections)
	}
}

func TestLibrariesConsolePresentAppsAndFreshness(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := context.Background()

	// Seed a book plugin library and a video plugin library with declared kinds.
	bookDecl := plugins.MediaKindMeta{
		Key:     "book",
		Label:   "Books",
		Media:   string(core.MediaClassBook),
		Library: plugins.KindLibraryDecl{Name: "Books"},
		Levels:  []plugins.KindLevel{{Key: "book", Label: "Book", Playable: true}},
		Browse:  plugins.KindBrowseDecl{Search: true},
		Sync:    plugins.KindSyncDecl{Mode: plugins.KindSyncPush},
	}
	bookRes := libraries.ResolveKindPresentations(libraries.KindPresentationInput{
		Media:  bookDecl.Media,
		Levels: []libraries.KindPresentationLevel{{Key: "book", Playable: true}},
	}, core.PresentationOverrides{})
	bookLib, err := a.libraries.UpsertPluginLibrary(ctx, "demo.books", "book", libraries.PluginLibraryDecl{
		Name:    "Books",
		Present: bookRes.Effective,
	})
	if err != nil {
		t.Fatal(err)
	}

	clipDecl := plugins.MediaKindMeta{
		Key:     "clip",
		Label:   "Clips",
		Media:   string(core.MediaClassVideo),
		Library: plugins.KindLibraryDecl{Name: "Studio Clips"},
		Levels:  []plugins.KindLevel{{Key: "clip", Label: "Clip", Playable: true}},
		Browse:  plugins.KindBrowseDecl{Search: true},
		Sync:    plugins.KindSyncDecl{Mode: plugins.KindSyncPush},
	}
	clipRes := libraries.ResolveKindPresentations(libraries.KindPresentationInput{
		Media:  clipDecl.Media,
		Levels: []libraries.KindPresentationLevel{{Key: "clip", Playable: true}},
	}, core.PresentationOverrides{})
	clipLib, err := a.libraries.UpsertPluginLibrary(ctx, "demo.clips", "clip", libraries.PluginLibraryDecl{
		Name:    "Studio Clips",
		Present: clipRes.Effective,
	})
	if err != nil {
		t.Fatal(err)
	}

	c := &librariesConsole{app: a}
	items, _, err := c.services()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := items.UpsertKind(ctx, "demo.books", bookLib.ID, bookDecl, false); err != nil {
		t.Fatal(err)
	}
	if _, err := items.UpsertKind(ctx, "demo.clips", clipLib.ID, clipDecl, false); err != nil {
		t.Fatal(err)
	}

	h := c.handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	bookPath := "/" + strconv.FormatInt(int64(bookLib.ID), 10)
	clipPath := "/" + strconv.FormatInt(int64(clipLib.ID), 10)

	// GET returns resolved presentations showing Plex unavailable on Books.
	w := call("POST", bookPath, "")
	if w.Code != 200 {
		t.Fatalf("GET book %d %s", w.Code, w.Body)
	}
	var dto libraryDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatal(err)
	}
	if dto.HasVideo || dto.Presentations == nil || dto.Presentations.MediaClass != core.MediaClassBook {
		t.Fatalf("book hasVideo=%v, presentations=%+v", dto.HasVideo, dto.Presentations)
	}
	var plexApp core.ResolvedAppPresentation
	for _, ap := range dto.Presentations.Apps {
		if ap.App == "plex" {
			plexApp = ap
		}
	}
	if plexApp.Available || !strings.Contains(plexApp.Reason, "book") {
		t.Fatalf("book plex app = %+v, want unavailable with book reason", plexApp)
	}

	// Attempting to turn Plex ON for Books returns HTTP 400 with plain-language reason.
	bad := call("PATCH", bookPath, `{"presentApps":{"plex":true}}`)
	if bad.Code != 400 || !strings.Contains(bad.Body.String(), "Plex does not have a book library type.") {
		t.Fatalf("enabling plex on book = %d %s, want 400", bad.Code, bad.Body)
	}

	// Turning MediaBrowser OFF saves sticky override and bumps Libraries freshness.
	genBefore := a.browseFreshness().Libraries
	w = call("PATCH", bookPath, `{"presentApps":{"mediaBrowser":false}}`)
	if w.Code != 200 {
		t.Fatalf("PATCH mediaBrowser off = %d %s", w.Code, w.Body)
	}
	if a.browseFreshness().Libraries <= genBefore {
		t.Fatalf("Libraries freshness did not advance after PATCH presentApps")
	}
	stored, err := a.libraries.Get(ctx, bookLib.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Present.MediaBrowser != nil || stored.Present.Vela == nil {
		t.Fatalf("book stored present = %+v", stored.Present)
	}
	if stored.PresentOverrides.MediaBrowser == nil || *stored.PresentOverrides.MediaBrowser {
		t.Fatalf("book stored overrides = %+v", stored.PresentOverrides)
	}

	// AdapterOnly toggles all apps off and back while keeping sticky mediaBrowser=false.
	if w := call("PATCH", bookPath, `{"presentApps":{"adapterOnly":true}}`); w.Code != 200 {
		t.Fatalf("PATCH adapterOnly true = %d %s", w.Code, w.Body)
	}
	var adapterDTO libraryDTO
	w = call("POST", bookPath, "")
	if err := json.Unmarshal(w.Body.Bytes(), &adapterDTO); err != nil {
		t.Fatal(err)
	}
	if adapterDTO.HasVideo || adapterDTO.Presentations == nil || !adapterDTO.Presentations.AdapterOnly {
		t.Fatalf("adapter-only book hasVideo=%v, presentations=%+v", adapterDTO.HasVideo, adapterDTO.Presentations)
	}
	stored, _ = a.libraries.Get(ctx, bookLib.ID)
	if !stored.Present.AdapterOnly || stored.Present.Vela != nil {
		t.Fatalf("adapterOnly true present = %+v", stored.Present)
	}
	if w := call("PATCH", bookPath, `{"presentApps":{"adapterOnly":false}}`); w.Code != 200 {
		t.Fatalf("PATCH adapterOnly false = %d %s", w.Code, w.Body)
	}
	stored, _ = a.libraries.Get(ctx, bookLib.ID)
	if stored.Present.AdapterOnly || stored.Present.Vela == nil || stored.Present.MediaBrowser != nil {
		t.Fatalf("adapterOnly false present = %+v (want vela on, mediaBrowser still off)", stored.Present)
	}

	// Turning Plex OFF on a video plugin library persists sticky Plex=false override.
	w = call("PATCH", clipPath, `{"presentApps":{"plex":false}}`)
	if w.Code != 200 {
		t.Fatalf("PATCH clip plex off = %d %s", w.Code, w.Body)
	}
	var clipDTO libraryDTO
	if err := json.Unmarshal(w.Body.Bytes(), &clipDTO); err != nil || !clipDTO.HasVideo {
		t.Fatalf("clip hasVideo=%v, error=%v", clipDTO.HasVideo, err)
	}
	storedClip, err := a.libraries.Get(ctx, clipLib.ID)
	if err != nil {
		t.Fatal(err)
	}
	if storedClip.Present.Plex != nil || storedClip.PresentOverrides.Plex == nil || *storedClip.PresentOverrides.Plex {
		t.Fatalf("clip library after plex off = present:%+v overrides:%+v", storedClip.Present, storedClip.PresentOverrides)
	}

	// Turning Plex OFF on a published catalogue library immediately removes it from Plex sections.
	customLib, err := a.libraries.Create(ctx, "Studio Picks", core.TypeMovie, nil, "show", core.Presentations{
		Plex: &core.PlexPresentation{Base: "movie"},
	})
	if err != nil {
		t.Fatal(err)
	}
	customPath := "/" + strconv.FormatInt(int64(customLib.ID), 10)
	plexExp, err := a.newSurfaceExperience("plex")
	if err != nil {
		t.Fatal(err)
	}
	srv := plex.NewServer(plex.Deps{Host: frontend.Host{Experience: plexExp, Sessions: sessions.NewLocalRuntime(sessions.LocalRuntimeDeps{})}, DisableEnrichment: true})
	defer srv.Close()

	hasCustom := func() bool {
		for _, s := range srv.LibrarySections() {
			if s.ID == int(customLib.ID) {
				return true
			}
		}
		return false
	}
	if !hasCustom() {
		t.Fatalf("custom library missing from Plex before toggle: %+v", srv.LibrarySections())
	}
	if w := call("PATCH", customPath, `{"presentApps":{"plex":false}}`); w.Code != 200 {
		t.Fatalf("PATCH custom plex off = %d %s", w.Code, w.Body)
	}
	if hasCustom() {
		t.Fatalf("custom library still in Plex after turning Plex switch off: %+v", srv.LibrarySections())
	}
}

func TestLibrariesConsoleFieldValuesAPI(t *testing.T) {
	ctx := context.Background()
	// The item writes seed the facet data. They do not exercise the SQLite
	// write budget, which can expire during fixture setup on a busy runner.
	a := setupTestAppWith(t, true, Options{fixtureDisablePluginWriteChunkBudget: true})
	decl := plugins.MediaKindMeta{
		Key:     "book",
		Label:   "Books",
		Library: plugins.KindLibraryDecl{Name: "Books"},
		Levels:  []plugins.KindLevel{{Key: "book", Label: "Book", Playable: true}},
		Fields: []plugins.KindField{
			{Key: "tags", Type: "strings", Label: "Tags", Indexed: true, Values: []string{"Sci-Fi", "Unseen", "Café"}, Rules: new(false)},
			{Key: "author", Type: "people", Label: "Author", Rules: new(false)},
			{Key: "genre", Type: "string", Label: "Genre", Indexed: true},
		},
		Browse: plugins.KindBrowseDecl{Sorts: []string{"title"}, Facets: []string{"tags"}},
		Sync:   plugins.KindSyncDecl{Mode: plugins.KindSyncPush},
	}
	lib, err := a.libraries.UpsertPluginLibrary(ctx, "demo.books", "book", libraries.PluginLibraryDecl{Name: "Books"})
	if err != nil {
		t.Fatal(err)
	}
	c := &librariesConsole{app: a}
	items, _, err := c.services()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := items.UpsertKind(ctx, "demo.books", lib.ID, decl, false); err != nil {
		t.Fatal(err)
	}
	if _, err := items.UpsertItems(ctx, "demo.books", "book", []core.KindItem{
		{ID: "1", Level: "book", Title: "One", Playable: true, Fields: map[string]json.RawMessage{"tags": json.RawMessage(`["Sci-Fi","Extra"]`)}},
		{ID: "2", Level: "book", Title: "Two", Playable: true, Fields: map[string]json.RawMessage{"tags": json.RawMessage(`["Sci-Fi"]`)}},
	}); err != nil {
		t.Fatal(err)
	}

	choices := c.buildLibraryTabsDTO(ctx, lib).AvailableFacets
	var genreOffered bool
	for _, facet := range choices.Collections {
		if facet.ID == "tags" {
			t.Fatal("hidden field offered as a collection facet")
		}
		genreOffered = genreOffered || facet.ID == "genre"
	}
	if !genreOffered || len(choices.People) != 0 {
		t.Fatalf("unexpected facet choices: %+v", choices)
	}

	h := c.handler()
	get := func(query string) (int, struct {
		Field     string                   `json:"field"`
		Values    []pluginitems.FacetCount `json:"values"`
		More      bool                     `json:"more"`
		Truncated bool                     `json:"truncated"`
	}) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/"+strconv.FormatInt(int64(lib.ID), 10)+"/facets/tags?"+query, nil)
		h.ServeHTTP(w, r)
		var out struct {
			Field     string                   `json:"field"`
			Values    []pluginitems.FacetCount `json:"values"`
			More      bool                     `json:"more"`
			Truncated bool                     `json:"truncated"`
		}
		if w.Code == 200 {
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return w.Code, out
	}

	// Count-ordered with declared zero-count values paged 2 at a time.
	code, p1 := get("order=count&declared=1&limit=2&offset=0")
	if code != 200 || !p1.More || len(p1.Values) != 2 || p1.Values[0].Value != "Sci-Fi" || p1.Values[0].Count != 2 || p1.Values[1].Value != "Extra" {
		t.Fatalf("page 1 = %d %+v", code, p1)
	}
	code, p2 := get("order=count&declared=1&limit=2&offset=2")
	if code != 200 || p2.More || len(p2.Values) != 2 || p2.Values[0].Value != "Unseen" || p2.Values[0].Count != 0 || p2.Values[1].Value != "Café" {
		t.Fatalf("page 2 = %d %+v", code, p2)
	}

	// Folded search finds diacritic declared value even before any item has it.
	code, pq := get("order=count&declared=1&q=cafe")
	if code != 200 || pq.More || len(pq.Values) != 1 || pq.Values[0].Value != "Café" || pq.Values[0].Count != 0 {
		t.Fatalf("folded query = %d %+v", code, pq)
	}
}

func TestLocalizedConsoleKindLabels(t *testing.T) {
	decl := plugins.MediaKindMeta{
		Fields: []plugins.KindField{
			{Key: "narrator", Label: "$t:filters.narrator"},
			{Key: "platform", Label: "Game platform"},
			{Key: "releaseYear", Label: "$t:missing"},
		},
		Levels: []plugins.KindLevel{{Key: "book", Label: "$t:level.book"}},
	}
	text := map[string]string{"filters.narrator": "Narrateur", "level.book": "Livre"}
	localized := localizedConsoleKind(decl, func(key string) (string, bool) {
		value, ok := text[key]
		return value, ok
	})
	if got := localized.Fields; got[0].Label != "Narrateur" || got[1].Label != "Game platform" || got[2].Label != "" {
		t.Errorf("unexpected fields: %+v", got)
	}
	if localized.Levels[0].Label != "Livre" {
		t.Errorf("unexpected levels: %+v", localized.Levels)
	}
	if decl.Fields[0].Label != "$t:filters.narrator" || decl.Levels[0].Label != "$t:level.book" {
		t.Fatal("localizing labels mutated the stored kind declaration")
	}
}

func TestLibraryConsoleCountsTitlesAndContainers(t *testing.T) {
	decl := plugins.MediaKindMeta{Levels: []plugins.KindLevel{
		{Key: "collection", Container: true},
		{Key: "entry", Launchable: true},
		{Key: "part"},
	}}
	tally := map[string]int{"collection": 5, "entry": 4812, "part": 10}
	titles, containers := kindLibraryCounts(decl, tally, 4827)
	if titles != 4812 || containers == nil || *containers != 5 {
		t.Fatalf("launchable hierarchy counted %d titles and %v containers", titles, containers)
	}
	decl.Levels[1].Launchable = false
	titles, containers = kindLibraryCounts(decl, tally, 4827)
	if titles != 10 || containers == nil || *containers != 5 {
		t.Fatalf("media hierarchy counted %d titles and %v containers", titles, containers)
	}
}

// withoutDVRViews leaves out the Recorded TV and Recorded Movies libraries
// Ether adds by itself; the lifecycle test is about the owner's sections.
func withoutDVRViews(views []frontend.View) []frontend.View {
	out := views[:0:0]
	for _, v := range views {
		if v.PluginID != dvrLibraryPlugin {
			out = append(out, v)
		}
	}
	return out
}

func TestLibrariesConsoleDefaultsMixedAndArrGuard(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := context.Background()
	c := &librariesConsole{app: a}
	h := c.handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// 1. Folder library with omitted present defaults to Vela, Plex, and Jellyfin/Emby.
	folderDir := t.TempDir()
	w := call("POST", "/", fmt.Sprintf(`{"name":"Media Disk","mediaType":"","folderPaths":[%q]}`, folderDir))
	if w.Code != http.StatusCreated {
		t.Fatalf("create folder library = %d %s", w.Code, w.Body)
	}
	var folderDTO libraryDTO
	if err := json.Unmarshal(w.Body.Bytes(), &folderDTO); err != nil {
		t.Fatal(err)
	}
	if folderDTO.MediaType != "" {
		t.Fatalf("folder library mediaType = %q, want empty (mixed)", folderDTO.MediaType)
	}
	if folderDTO.Present.Vela == nil || folderDTO.Present.Plex == nil || folderDTO.Present.MediaBrowser == nil {
		t.Fatalf("new folder library must default to Vela/Plex/MediaBrowser: %+v", folderDTO.Present)
	}

	// Explicit empty present object remains console-only.
	w = call("POST", "/", `{"name":"Console Only","mediaType":"movie","present":{}}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create console-only = %d %s", w.Code, w.Body)
	}
	var consoleDTO libraryDTO
	if err := json.Unmarshal(w.Body.Bytes(), &consoleDTO); err != nil {
		t.Fatal(err)
	}
	if consoleDTO.Present.Vela != nil || consoleDTO.Present.Plex != nil || consoleDTO.Present.MediaBrowser != nil {
		t.Fatalf("explicit empty present must stay console-only: %+v", consoleDTO.Present)
	}

	// 2. Mixed movie+TV catalogue libraries work via mediaType "" or "mixed".
	for _, rawType := range []string{"", "mixed"} {
		w = call("POST", "/", fmt.Sprintf(`{"name":"All Video %s","mediaType":%q,"sources":["tmdb-movies","tmdb-tv"]}`, rawType, rawType))
		if w.Code != http.StatusCreated {
			t.Fatalf("create mixed (%q) = %d %s", rawType, w.Code, w.Body)
		}
		var mixedDTO libraryDTO
		if err := json.Unmarshal(w.Body.Bytes(), &mixedDTO); err != nil {
			t.Fatal(err)
		}
		if mixedDTO.MediaType != "" || mixedDTO.Present.Vela == nil || mixedDTO.Present.Plex == nil || mixedDTO.Present.MediaBrowser == nil {
			t.Fatalf("mixed (%q) dto = %+v", rawType, mixedDTO)
		}
	}
	if _, err := a.libraries.CreateWithSources(ctx, "Bad Kind", "bogus", nil, "show", core.Presentations{}, nil); err == nil ||
		!strings.Contains(err.Error(), "movie, show, home-video, or empty for mixed") {
		t.Fatalf("invalid mediaType error = %v, want updated kinds list", err)
	}

	// 3. Arr PATCH guard rejects replacing an Arr source or adding one to another library.
	arrLib, err := a.libraries.CreateWithSources(ctx, "Radarr Movies", core.TypeMovie, nil, "show",
		libraries.DefaultCataloguePresentations(core.TypeMovie), nil,
		libraries.WithCatalogueSources([]string{"arr:1"}))
	if err != nil {
		t.Fatal(err)
	}
	arrPath := "/" + strconv.FormatInt(int64(arrLib.ID), 10)
	w = call("PATCH", arrPath, `{"sources":["tmdb-movies"]}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "This library keeps its original integration source") {
		t.Fatalf("patch arr library sources = %d %s, want 400 Arr guard", w.Code, w.Body)
	}
	consolePath := "/" + strconv.FormatInt(int64(consoleDTO.ID), 10)
	w = call("PATCH", consolePath, `{"sources":["arr:1"]}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "This library keeps its original integration source") {
		t.Fatalf("patch adding arr source = %d %s, want 400 Arr guard", w.Code, w.Body)
	}
}

func TestLibrariesConsoleManualPicksAreScoped(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	movie := core.Title{
		Key: core.MovieKey(701), Title: "Picked movie", Type: core.TypeMovie,
		Released:     time.Date(2004, 1, 1, 0, 0, 0, 0, time.UTC),
		HomeReleased: time.Date(2004, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := a.catalog.UpsertTitle(ctx, movie, true); err != nil {
		t.Fatal(err)
	}
	c := &librariesConsole{app: a}
	makeLibrary := func(name string) core.Library {
		t.Helper()
		lib, err := a.libraries.Create(ctx, name, core.TypeMovie, nil, "", core.Presentations{}, libraries.WithCatalogueSources([]string{"manual"}))
		if err != nil {
			t.Fatal(err)
		}
		return lib
	}
	picked, other := makeLibrary("Picked"), makeLibrary("Other")
	read := func(lib core.Library) []core.Title {
		t.Helper()
		page, err := c.browseTitles(ctx, lib, core.Filter{}, core.BrowseQuery{Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		return page.Items
	}
	if items := read(picked); len(items) != 0 {
		t.Fatalf("new manual library contains %v", items)
	}
	path := "/" + strconv.FormatInt(int64(picked.ID), 10) + "/titles/" + movie.Key.String()
	for range 2 {
		w := httptest.NewRecorder()
		c.handler().ServeHTTP(w, httptest.NewRequest(http.MethodPut, path, nil))
		if w.Code != http.StatusNoContent {
			t.Fatalf("add: %d %s", w.Code, w.Body)
		}
	}
	if items := read(picked); len(items) != 1 || items[0].Key != movie.Key {
		t.Fatalf("picked library contains %v", items)
	}
	if items := read(other); len(items) != 0 {
		t.Fatalf("other manual library contains %v", items)
	}
}

func TestLibrariesConsolePickableAndCollectionPicks(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	movie := core.Title{
		Key: core.MovieKey(702), Title: "Curated Pick", Type: core.TypeMovie,
		IDs:          core.IDs{TMDB: 702},
		Released:     time.Date(2012, 1, 1, 0, 0, 0, 0, time.UTC),
		HomeReleased: time.Date(2012, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := a.catalog.UpsertTitle(ctx, movie, true); err != nil {
		t.Fatal(err)
	}
	manualLib, err := a.libraries.Create(ctx, "Manual Picks", core.TypeMovie, nil, "", core.Presentations{}, libraries.WithCatalogueSources([]string{"manual"}))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := a.collections.CreateSpec(ctx, core.CollectionSpec{
		Name: "Weekend Picks", MediaType: "movie",
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{movie.Key.String()}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := (&librariesConsole{app: a}).handler()
	created := httptest.NewRecorder()
	h.ServeHTTP(created, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"Weekend Library","collectionId":`+spec.ID+`,"mediaType":"movie"}`)))
	var collLib libraryDTO
	if created.Code != http.StatusCreated || json.Unmarshal(created.Body.Bytes(), &collLib) != nil {
		t.Fatalf("create collection library: %d %s", created.Code, created.Body)
	}

	pickable := httptest.NewRecorder()
	h.ServeHTTP(pickable, httptest.NewRequest(http.MethodGet, "/pickable", nil))
	var choices []struct {
		ID        core.LibraryID `json:"id"`
		Name      string         `json:"name"`
		MediaType core.MediaType `json:"mediaType"`
	}
	if pickable.Code != http.StatusOK || json.Unmarshal(pickable.Body.Bytes(), &choices) != nil {
		t.Fatalf("pickable: %d %s", pickable.Code, pickable.Body)
	}
	var gotIDs []core.LibraryID
	for _, ch := range choices {
		gotIDs = append(gotIDs, ch.ID)
	}
	if len(gotIDs) != 2 || gotIDs[0] != manualLib.ID || gotIDs[1] != collLib.ID {
		t.Fatalf("pickable choices = %+v, want manual (%d) and collection (%d)", choices, manualLib.ID, collLib.ID)
	}

	addReq := httptest.NewRequest(http.MethodPut, "/"+strconv.FormatInt(int64(collLib.ID), 10)+"/titles/"+movie.Key.String(), nil)
	addRec := httptest.NewRecorder()
	h.ServeHTTP(addRec, addReq)
	if addRec.Code != http.StatusNoContent {
		t.Fatalf("add to collection library: %d %s", addRec.Code, addRec.Body)
	}
	// Membership check and pickable ?title= report the added title.
	memReq := httptest.NewRequest(http.MethodPost, "/"+strconv.FormatInt(int64(collLib.ID), 10)+"/titles/membership", strings.NewReader(`{"keys":["`+movie.Key.String()+`"]}`))
	memRec := httptest.NewRecorder()
	h.ServeHTTP(memRec, memReq)
	var mem map[string]bool
	if memRec.Code != http.StatusOK || json.Unmarshal(memRec.Body.Bytes(), &mem) != nil || !mem[movie.Key.String()] {
		t.Fatalf("membership after add: %d %s", memRec.Code, memRec.Body)
	}
	pickWithTitle := httptest.NewRecorder()
	h.ServeHTTP(pickWithTitle, httptest.NewRequest(http.MethodGet, "/pickable?title="+movie.Key.String(), nil))
	var withTitle []struct {
		ID       core.LibraryID `json:"id"`
		Included bool           `json:"included"`
	}
	if pickWithTitle.Code != http.StatusOK || json.Unmarshal(pickWithTitle.Body.Bytes(), &withTitle) != nil {
		t.Fatalf("pickable?title: %d %s", pickWithTitle.Code, pickWithTitle.Body)
	}
	if len(withTitle) != 2 || withTitle[0].Included || !withTitle[1].Included {
		t.Fatalf("pickable?title = %+v, want manual=false collection=true", withTitle)
	}
	// Removing the title clears membership.
	delRec := httptest.NewRecorder()
	h.ServeHTTP(delRec, httptest.NewRequest(http.MethodDelete, "/"+strconv.FormatInt(int64(collLib.ID), 10)+"/titles/"+movie.Key.String(), nil))
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("remove from collection library: %d %s", delRec.Code, delRec.Body)
	}
	memRec2 := httptest.NewRecorder()
	h.ServeHTTP(memRec2, httptest.NewRequest(http.MethodPost, "/"+strconv.FormatInt(int64(collLib.ID), 10)+"/titles/membership", strings.NewReader(`{"keys":["`+movie.Key.String()+`"]}`)))
	var mem2 map[string]bool
	if memRec2.Code != http.StatusOK || json.Unmarshal(memRec2.Body.Bytes(), &mem2) != nil || mem2[movie.Key.String()] {
		t.Fatalf("membership after remove: %d %s", memRec2.Code, memRec2.Body)
	}
	// Wrong media type is rejected with 400.
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, httptest.NewRequest(http.MethodPut, "/"+strconv.FormatInt(int64(collLib.ID), 10)+"/titles/"+core.ShowKey(99).String(), nil))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("wrong type status = %d, want 400", badRec.Code)
	}
}
