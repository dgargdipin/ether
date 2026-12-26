package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
)

func TestLibrariesConsoleRulesPreviewAndPluginsSetup(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := context.Background()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	rel := time.Date(2015, 3, 1, 0, 0, 0, 0, time.UTC)
	for _, title := range []core.Title{
		{Key: core.MovieKey(201), Type: core.TypeMovie, Title: "US Action", Language: "en", Genres: []string{"Action"}, Released: rel, HomeReleased: rel},
		{Key: core.MovieKey(202), Type: core.TypeMovie, Title: "FR Action", Language: "fr", Genres: []string{"Action"}, Released: rel, HomeReleased: rel},
		{Key: core.MovieKey(203), Type: core.TypeMovie, Title: "JP Action", Language: "ja", Genres: []string{"Action"}, Released: rel, HomeReleased: rel},
		{Key: core.ShowKey(301), Type: core.TypeShow, Title: "FR Drama Show", Language: "fr", Genres: []string{"Drama"}, Released: rel, LastAirDate: rel.AddDate(0, 0, 63), LeafCount: 10},
	} {
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}

	c := &librariesConsole{app: a}
	h := c.handler()
	call := func(handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	// Save a canonical Movies rule (hide French movies) via PATCH /1; TV Shows remain unaffected.
	w := call(h, "PATCH", "/1", `{"rules":[{"name":"No French Movies","mediaType":"movie","match":"all","rules":[{"field":"language","op":"is","value":"fr"}]}],"visibilityDefault":"show"}`)
	if w.Code != 200 {
		t.Fatalf("patch movies rules %d %s", w.Code, w.Body)
	}
	if a.catalog.Visible(context.Background(), &core.Title{Key: core.MovieKey(202), Type: core.TypeMovie, Language: "fr", Released: rel}) {
		t.Fatal("canonical Movies rule did not apply to catalog visibility")
	}
	if !a.catalog.Visible(context.Background(), &core.Title{Key: core.ShowKey(301), Type: core.TypeShow, Language: "fr", Released: rel}) {
		t.Fatal("Movies rule leaked onto TV Shows")
	}

	// Create an Action saved-filter library and add an extra rule hiding Japanese movies on it.
	w = call(h, "POST", "/", `{"name":"Action Picks","mediaType":"movie"}`)
	if w.Code != 201 {
		t.Fatalf("create filter library %d %s", w.Code, w.Body)
	}
	var filterLib libraryDTO
	if err := json.Unmarshal(w.Body.Bytes(), &filterLib); err != nil {
		t.Fatal(err)
	}
	fid := strconv.FormatInt(int64(filterLib.ID), 10)
	w = call(h, "PATCH", "/"+fid, `{"rules":[{"name":"No JP","mediaType":"movie","match":"all","rules":[{"field":"language","op":"is","value":"ja"}]}]}`)
	if w.Code != 200 {
		t.Fatalf("patch filter library rules %d %s", w.Code, w.Body)
	}

	// Browsing the filter library hides both FR (canonical Movies rule) and JP (filter library rule), leaving US Action.
	w = call(h, "POST", "/"+fid+"/items", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "US Action") || strings.Contains(w.Body.String(), "FR Action") || strings.Contains(w.Body.String(), "JP Action") {
		t.Fatalf("filter library items = %d %s", w.Code, w.Body)
	}

	// Scoped preview for the filter library sees 2 canonical candidates and 1 hidden by extra rule.
	freshLib, err := a.libraries.Get(ctx, filterLib.ID)
	if err != nil {
		t.Fatal(err)
	}
	sf := libraryScopeFilter(freshLib, core.Filter{RuleVisibility: "all"})
	rawPrev, err := a.catalog.PreviewVisibilityScoped(ctx, freshLib.Rules, freshLib.VisibilityDefault, &sf)
	if err != nil {
		t.Fatal(err)
	}
	prev := rawPrev.(catalog.VisibilityPreview)
	if prev.Total != 2 || prev.Hidden != 1 || prev.Visible != 1 {
		t.Fatalf("admin CatalogVisibility for filter library = %+v", prev)
	}

	// HTTP /ether/api/catalog/visibility/preview on a custom library (id > 2):
	// 1) An incomplete rule is omitted gracefully (200 OK, real totals, 0 catch count).
	// 2) A genuinely invalid rule returns 400 invalid_filter, never 500.
	// 3) A missing library returns 404 not_found, never 500.
	callAdmin := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "http://localhost/ether/api/catalog/visibility/preview", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1000"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Plex-Token", "test-owner")
		r.Header.Set("X-Ether-Request", "1")
		w := httptest.NewRecorder()
		a.handler.ServeHTTP(w, r)
		return w
	}
	w = callAdmin(`{"libraryId":` + fid + `,"visibilityDefault":"show","exclusions":[{"name":"No JP","mediaType":"movie","match":"all","rules":[{"field":"language","op":"is","value":"ja"}]},{"name":"","mediaType":"movie","match":"all","rules":[{"field":"genre","op":"in","value":[]}]},{"name":"","mediaType":"movie","match":"all","rules":[{"field":"browse:year","op":"is","value":""}]}]}`)
	if w.Code != 200 {
		t.Fatalf("visibility preview with incomplete rules = %d %s", w.Code, w.Body)
	}
	var httpPrev catalog.VisibilityPreview
	if err := json.Unmarshal(w.Body.Bytes(), &httpPrev); err != nil {
		t.Fatal(err)
	}
	if httpPrev.Total != 2 || httpPrev.Hidden != 1 || httpPrev.Visible != 1 || len(httpPrev.Rules) != 3 || httpPrev.Rules[0].Movies != 1 || httpPrev.Rules[1].Movies != 0 || httpPrev.Rules[2].Movies != 0 {
		t.Fatalf("visibility preview with incomplete rules = %+v", httpPrev)
	}

	w = callAdmin(`{"libraryId":` + fid + `,"visibilityDefault":"show","exclusions":[{"name":"Bad","mediaType":"movie","match":"all","rules":[{"field":"bogus","op":"is","value":"x"}]}]}`)
	if w.Code != 400 {
		t.Fatalf("visibility preview with invalid rule on custom library = %d %s, want 400", w.Code, w.Body)
	}

	w = callAdmin(`{"libraryId":999999,"visibilityDefault":"show","exclusions":[]}`)
	if w.Code != 404 {
		t.Fatalf("visibility preview on missing library = %d %s, want 404", w.Code, w.Body)
	}

	// GET / on plugins-setup lists content-kind plugins (empty when none installed).
	sh := c.setupHandler()
	w = call(sh, "GET", "/", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"plugins"`) {
		t.Fatalf("plugins-setup list = %d %s", w.Code, w.Body)
	}
}

func TestChildLibraryChoicesUseRatingAndLibraryMembership(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	released := time.Date(2015, 3, 1, 0, 0, 0, 0, time.UTC)
	for _, title := range []core.Title{
		{Key: core.MovieKey(701), Type: core.TypeMovie, Title: "First title", Language: "en", ContentRating: "PG", Released: released, HomeReleased: released},
		{Key: core.MovieKey(702), Type: core.TypeMovie, Title: "Second title", Language: "fr", ContentRating: "R", Released: released, HomeReleased: released},
	} {
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	h := (&librariesConsole{app: a}).handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	lib := call(http.MethodPost, "/", `{"name":"Second shelf","mediaType":"movie"}`)
	var dto libraryDTO
	if lib.Code != http.StatusCreated || json.Unmarshal(lib.Body.Bytes(), &dto) != nil {
		t.Fatalf("create library = %d %s", lib.Code, lib.Body)
	}
	rules := call(http.MethodPatch, "/"+strconv.FormatInt(int64(dto.ID), 10),
		`{"rules":[{"name":"Hide English titles","mediaType":"movie","match":"all","rules":[{"field":"language","op":"is","value":"en"}]}]}`)
	if rules.Code != http.StatusOK {
		t.Fatalf("set library membership = %d %s", rules.Code, rules.Body)
	}
	for _, tc := range []struct{ rating, want string }{{"PG", "above"}, {"R", "fits"}} {
		res := call(http.MethodGet, "/child-setup?rating="+tc.rating, "")
		var choices map[core.LibraryID]string
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &choices) != nil ||
			choices[dto.ID] != tc.want || choices[1] != "fits" {
			t.Errorf("choices for %s = %d %s, want %s for library %d", tc.rating, res.Code, res.Body, tc.want, dto.ID)
		}
	}
}
