package perfharness

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func TestSiloDeepTitleSeek(t *testing.T) {
	steps := siloLibrarySteps()
	letters, deep := steps[0], steps[1]
	if letters.Method != http.MethodPost || letters.Path != "/api/v2/catalog/letters" ||
		letters.ExpectedStatus != http.StatusOK || deep.ExpectedStatus != http.StatusOK {
		t.Fatalf("unexpected catalogue steps: %s %s, %s %s", letters.Method, letters.Path, deep.Method, deep.Path)
	}
	for _, tc := range []struct {
		name     string
		body     string
		want     string
		wantDeep bool
	}{
		{"use an advertised run near 15k", `{"total":30000,"runs":[{"position":0},{"position":14500},{"position":15200}]}`, "15200", true},
		{"prefer a deep run over a direct offset", `{"total":100000,"runs":[{"position":0},{"position":4000},{"position":50000}]}`, "50000", true},
		{"leave room for all 100 titles", `{"total":12000,"runs":[{"position":0},{"position":11200},{"position":11950}]}`, "11200", true},
		{"raw offset ceiling is not deep", `{"total":8000,"runs":[{"position":4000}]}`, "4000", false},
		{"quick fixture still jumps to a real boundary", `{"total":2200,"runs":[{"position":0},{"position":300},{"position":1900}]}`, "1900", false},
		{"reject an index without a usable run", `{"total":2200,"runs":[{"position":0},{"position":2199}]}`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vars := map[string]string{"movieLibrary": "visible-library"}
			if accepted := letters.Accept([]byte(tc.body)); accepted != (tc.want != "") {
				t.Fatalf("accepted index = %t, want seek %q", accepted, tc.want)
			}
			if deep := AcceptSiloDeepTitleBoundary([]byte(tc.body)); deep != tc.wantDeep {
				t.Fatalf("accepted deep title boundary = %t, want %t", deep, tc.wantDeep)
			}
			if tc.want == "" {
				return
			}
			letters.Discover(vars, []byte(tc.body))
			path, missing, ok := expand(deep.Path, vars)
			if !ok {
				t.Fatalf("deep title request lacks %s", missing)
			}
			u, err := url.Parse(path)
			if err != nil {
				t.Fatal(err)
			}
			q := u.Query()
			if u.Path != "/api/v2/catalog" || q.Get("seek") != tc.want || q.Has("cursor") || q.Get("limit") != "100" ||
				q.Get("library_id") != "visible-library" || q.Get("type") != "movie" || q.Get("sort") != "title" || q.Get("source") != "query" {
				t.Fatalf("unexpected title seek %q", path)
			}
		})
	}
	item := `{"type":"movie","content_id":"visible-movie"}`
	full := `{"items":[` + strings.Repeat(item+",", 99) + item + `]}`
	if !deep.Accept([]byte(full)) || deep.Accept([]byte(`{"items":[`+item+`]}`)) || deep.Accept([]byte(`{"items":[]}`)) {
		t.Fatal("the deep seek must return a full movie page")
	}
}

func TestSiloWatchlistMovieFlow(t *testing.T) {
	client := siloAppleTV()
	addMatrixSiloCoverage(&client)
	catalog := slices.IndexFunc(client.Steps, func(step Step) bool { return step.Name == "catalog movies title" })
	if catalog < 0 {
		t.Fatal("missing movie catalog discovery")
	}
	plugin := ids.RatingKeyGUID(core.PluginKey(1))
	alreadyListed := ids.RatingKeyGUID(core.MovieKey(101))
	visible := ids.RatingKeyGUID(core.MovieKey(102))
	series := ids.RatingKeyGUID(core.ShowKey(1))
	vars := map[string]string{"movieId": plugin}
	client.Steps[catalog].Discover(vars, []byte(fmt.Sprintf(`{"items":[
		{"content_id":%q,"type":"movie"},
		{"content_id":%q,"type":"movie","user_state":{"in_watchlist":true}},
		{"content_id":%q,"type":"movie"},
		{"content_id":%q,"type":"movie","user_state":{"in_watchlist":false}}
	]}`, plugin, alreadyListed, series, visible)))
	if vars["movieId"] != plugin || vars["siloWatchlistMovie"] != visible {
		t.Fatalf("unexpected Home and watchlist movie IDs: %#v", vars)
	}
	previous := catalog
	for _, tc := range []struct {
		name, method, path string
		status             int
	}{
		{"watchlist movie", http.MethodPut, "/api/v2/watchlist/" + visible, http.StatusNoContent},
		{"watchlist item", "", "/api/v2/watchlist/" + visible, http.StatusOK},
		{"read movie watchlist state", "", "/api/v2/watchlist/" + visible, http.StatusOK},
		{"watchlist page", "", "/api/v2/watchlist", http.StatusOK},
		{"unwatchlist movie", http.MethodDelete, "/api/v2/watchlist/" + visible, http.StatusNoContent},
	} {
		index := slices.IndexFunc(client.Steps, func(step Step) bool { return step.Name == tc.name })
		if index <= previous {
			t.Fatalf("missing or out-of-order step %q", tc.name)
		}
		step := client.Steps[index]
		path, _, ok := expand(step.Path, vars)
		if !ok || path != tc.path || step.Method != tc.method || step.ExpectedStatus != tc.status {
			t.Fatalf("%s: got %s %s with status %d", step.Name, step.Method, path, step.ExpectedStatus)
		}
		previous = index
	}
	good := fmt.Sprintf(`{"item_id":%q,"content_id":%q,"added_at":"2026-12-21T06:49:32.000Z"}`, visible, visible)
	wrongID := strings.Replace(good, `"content_id":"`+visible, `"content_id":"`+alreadyListed, 1)
	if !acceptSiloWatchlistMembership([]byte(good)) || acceptSiloWatchlistMembership([]byte(wrongID)) ||
		acceptSiloWatchlistMembership([]byte(fmt.Sprintf(`{"item_id":%q,"content_id":%q}`, visible, visible))) {
		t.Fatal("membership must identify one native movie and include its added time")
	}
	page := fmt.Sprintf(`{"items":[{"content_id":%q,"type":"movie","user_state":{"in_watchlist":true}}]}`, visible)
	if !acceptSiloWatchlistPage([]byte(page)) || acceptSiloWatchlistPage([]byte(`{"items":[]}`)) {
		t.Fatal("the watchlist page must render a watchlisted movie")
	}
}
