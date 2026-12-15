package collections_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/ratings"
)

// letterboxdPage1 uses the classic poster markup; page 2 the newer
// LazyPoster components.
const letterboxdPage1 = `<html><body><ul class="poster-list">
<li class="poster-container"><div class="really-lazy-load poster film-poster film-poster-1" data-film-id="1" data-film-slug="time-car" data-target-link="/film/time-car/"><img alt="Time Car" src="x.jpg"/></div></li>
<li class="poster-container"><div class="really-lazy-load poster film-poster" data-film-id="2" data-film-slug="mystery-film-x" data-target-link="/film/mystery-film-x/"><img alt="Mystery Film X" /></div></li>
</ul><div class="pagination"><a class="next" href="/someone/list/favourites/page/2/">Older</a></div></body></html>`

const letterboxdPage2 = `<html><body>
<div class="react-component" data-component-class="LazyPoster" data-item-name="Dream Heist (2010)" data-item-slug="dream-heist" data-item-link="/film/dream-heist/"></div>
<div class="react-component" data-component-class="LazyPoster" data-item-name="Nowhere Film (1999)" data-item-slug="nowhere-film"></div>
</body></html>`

func TestExternalListSources(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "Ether") {
			http.Error(w, "identify yourself", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/users/alice/lists/greats/items":
			if r.Header.Get("trakt-api-key") != "client-123" || r.Header.Get("trakt-api-version") != "2" {
				http.Error(w, "no key", http.StatusUnauthorized)
				return
			}
			w.Header().Set("X-Pagination-Page-Count", "2")
			if r.URL.Query().Get("page") == "2" {
				fmt.Fprint(w, `[{"type":"show","show":{"title":"Office Life","year":2005,"ids":{"tmdb":502}}}]`)
				return
			}
			fmt.Fprint(w, `[{"type":"movie","movie":{"title":"Space Saga","year":1977,"ids":{"tmdb":101,"imdb":"tt0000101"}}},
				{"type":"movie","movie":{"title":"Prison Hope","year":1994,"ids":{"imdb":"tt0000105"}}},
				{"type":"episode","show":{"title":"Chemistry Teacher","ids":{"tmdb":501}}}]`)
		case "/someone/list/favourites/":
			fmt.Fprint(w, letterboxdPage1)
		case "/someone/list/favourites/page/2/":
			fmt.Fprint(w, letterboxdPage2)
		case "/film/mystery-film-x/":
			fmt.Fprint(w, `<html><body class="film" data-tmdb-type="movie" data-tmdb-id="111"></body></html>`)
		case "/film/nowhere-film/":
			fmt.Fprint(w, `<html><body>no ids here</body></html>`)
		case "/lists/bob/top-picks/json":
			fmt.Fprint(w, `[{"id":108,"title":"Knight Returns","imdb_id":"tt0000108","mediatype":"movie","release_year":2008,"rank":1},
				{"id":509,"title":"Space Show","mediatype":"show","release_year":2013,"rank":2}]`)
		case "/lists/share/keyless-demo":
			q := r.URL.Query()
			if q.Get("ether_refresh") == "" || q.Has("apikey") {
				t.Error("share page must be fetched fresh and without credentials")
			}
			if q.Get("q_current_page") == "1" {
				if q.Get("append") != "yes" || q.Get("sort") != "srank" || r.Header.Get("X-Requested-With") != "XMLHttpRequest" {
					t.Errorf("unexpected page request: %s", r.URL)
				}
				fmt.Fprint(w, `<div class="card" data-media-id="9002" data-mediatype="show"><a href="https://www.themoviedb.org/tv/509"></a></div>`)
				return
			}
			fmt.Fprint(w, `<div id="list-items-count" data-total="2"></div><input id="sort" value="srank">
				<div class="card" data-media-id="9001" data-mediatype="movie"><a href="https://www.themoviedb.org/movie/108"></a></div>`)
		case "/lists/share/json-demo/json":
			if r.URL.Query().Has("apikey") || r.URL.Query().Get("ether_refresh") == "" {
				t.Error("share export must be fetched fresh and without credentials")
			}
			fmt.Fprint(w, `[{"id":108,"mediatype":"movie"}]`)
		case "/lists/share/Fixture_aB-012/items":
			if r.URL.Query().Get("apikey") != "fixture-key" || r.URL.Query().Get("unified") != "true" {
				http.Error(w, "missing configured credentials or unified mode", http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"items":[{"id":9999,"ids":{"tmdb":108},"mediatype":"movie"},{"id":509,"mediatype":"show"}]}`)
		case "/lists/bob/split/json":
			fmt.Fprint(w, `{"movies":[{"tmdb_id":104,"title":"Cyborg Hunter"}],"shows":[{"id":506,"title":"Nordic Bridge"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ext.Close()
	bases := collections.ExternalBases{TraktAPI: ext.URL, Letterboxd: ext.URL, MDBList: ext.URL, MDBListAPI: ext.URL}
	sealer := &boundSealer{values: map[string]string{}}
	e := newEnv(t, withOpts(collections.WithSealer(sealer), collections.WithExternalBases(bases), collections.WithUserAgent("Ether/test"),
		collections.WithTraktConfig(func() config.Trakt { return config.Trakt{ClientID: "client-123"} })))
	preview := func(src core.CollectionSource) *core.CollectionPreview {
		t.Helper()
		sp := spec("list", "mixed", []core.CollectionSource{src})
		sp.Sort, sp.SortDesc = "source", false
		p, err := e.svc.Preview(e.ctx, sp, 60)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	trakt := preview(core.CollectionSource{Kind: "traktList", URL: "https://trakt.tv/users/alice/lists/greats"})
	if got := strings.Join(titlesOf(trakt), ","); got != "Space Saga,Prison Hope,Chemistry Teacher,Office Life" {
		t.Fatalf("trakt: %s %v", got, trakt.Warnings)
	}

	lb := preview(core.CollectionSource{Kind: "letterboxdList", URL: "https://letterboxd.com/someone/list/favourites/"})
	got := titlesOf(lb)
	if strings.Join(got, ",") != "Time Car,Quiet Gem,Dream Heist" {
		t.Fatalf("letterboxd: %v %v", got, lb.Warnings)
	}
	if !strings.Contains(strings.Join(lb.Warnings, " "), "1 of 4") {
		t.Fatalf("letterboxd should report the unmatched film: %v", lb.Warnings)
	}
	// Matches are cached: a second evaluation does not refetch film pages.
	before := hits["/film/mystery-film-x/"]
	preview(core.CollectionSource{Kind: "letterboxdList", URL: "https://letterboxd.com/someone/list/favourites/"})
	if hits["/film/mystery-film-x/"] != before {
		t.Fatal("letterboxd film page refetched")
	}

	md := preview(core.CollectionSource{Kind: "mdblist", URL: "https://mdblist.com/lists/bob/top-picks"})
	if strings.Join(titlesOf(md), ",") != "Knight Returns,Space Show" {
		t.Fatalf("mdblist: %v %v", titlesOf(md), md.Warnings)
	}
	split := preview(core.CollectionSource{Kind: "mdblist", URL: "https://mdblist.com/lists/bob/split/"})
	if strings.Join(titlesOf(split), ",") != "Cyborg Hunter,Nordic Bridge" {
		t.Fatalf("mdblist object shape: %v %v", titlesOf(split), split.Warnings)
	}

	for token, want := range map[string]string{"keyless-demo": "Knight Returns,Space Show", "json-demo": "Knight Returns"} {
		got := preview(core.CollectionSource{Kind: "mdblist", URL: "https://mdblist.com/lists/share/" + token})
		if strings.Join(titlesOf(got), ",") != want || len(got.Warnings) != 0 {
			t.Fatalf("keyless MDBList %s: %v, warnings=%v", token, titlesOf(got), got.Warnings)
		}
	}
	private := preview(core.CollectionSource{Kind: "mdblist", URL: "https://mdblist.com/lists/share/private-demo"})
	if private.Total != 0 || len(private.Warnings) != 1 || !strings.Contains(private.Warnings[0], "Private lists need an MDBList API key.") {
		t.Fatalf("private MDBList without a key: %+v", private)
	}

	prefs := ratings.New(e.db.(*sql.DB), ratings.Options{Sealer: sealer})
	if err := prefs.SaveSettings(e.ctx, ratings.Settings{Provider: "mdblist", APIKey: "fixture-key", CacheHours: 24}); err != nil {
		t.Fatal(err)
	}
	shared := preview(core.CollectionSource{Kind: "mdblist", URL: "https://mdblist.com/lists/share/Fixture_aB-012?apikey=ignored"})
	if got := strings.Join(titlesOf(shared), ","); got != "Knight Returns,Space Show" {
		t.Fatalf("shared MDBList: %q, warnings=%v", got, shared.Warnings)
	}

	mu.Lock()
	for _, suffix := range []string{"", "/json", "/items"} {
		if hits["/lists/share/Fixture_aB-012"+suffix] != 1 {
			t.Errorf("expected one request to the private-list route with suffix %q", suffix)
		}
	}
	mu.Unlock()

	// Missing lists and missing credentials are warnings.
	missing := preview(core.CollectionSource{Kind: "mdblist", URL: "https://mdblist.com/lists/bob/gone"})
	if missing.Total != 0 || len(missing.Warnings) != 1 || !strings.Contains(missing.Warnings[0], "The list is private or the link no longer works.") {
		t.Fatalf("missing list: %+v", missing)
	}
	e2 := newEnv(t, withOpts(collections.WithExternalBases(bases)))
	p, err := e2.svc.Preview(e2.ctx, spec("t", "mixed", []core.CollectionSource{{Kind: "traktList", URL: "https://trakt.tv/users/alice/lists/greats"}}), 60)
	if err != nil || !strings.Contains(strings.Join(p.Warnings, " "), "client ID") {
		t.Fatalf("trakt without a client id: %+v %v", p, err)
	}
}

func TestMDBListSourceOrderAcrossPages(t *testing.T) {
	// A four-title excerpt of the public Oscar Winners JSON feed with list
	// rank descending. Without the URL's sort, the feed uses ascending rank.
	items := []string{
		`{"id":28966,"rank":1343000,"adult":0,"title":"Wings","tvdbid":6875,"imdb_id":"tt0018578","mediatype":"movie","release_year":1927}`,
		`{"id":42565,"rank":1342000,"adult":0,"title":"Underworld","tvdbid":34231,"imdb_id":"tt0018526","mediatype":"movie","release_year":1927}`,
		`{"id":82474,"rank":1341000,"adult":0,"title":"7th Heaven","tvdbid":24580,"imdb_id":"tt0018379","mediatype":"movie","release_year":1927}`,
		`{"id":102384,"rank":1340000,"adult":0,"title":"Two Arabian Knights","tvdbid":79619,"imdb_id":"tt0018515","mediatype":"movie","release_year":1927}`,
	}
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/lists/atalante421/oscar-winners/json" || q.Get("limit") != "2" {
			t.Errorf("unexpected MDBList request %s", r.URL)
			http.NotFound(w, r)
			return
		}
		page := slices.Clone(items)
		if q.Get("sort") != "srank" || q.Get("sortorder") != "desc" {
			slices.Reverse(page)
		}
		switch q.Get("offset") {
		case "0":
			page = page[:2]
		case "2":
			page = page[2:]
		case "4":
			page = nil
		default:
			t.Errorf("unexpected offset in MDBList request %s", r.URL)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, "["+strings.Join(page, ",")+"]")
	}))
	t.Cleanup(ext.Close)
	e := newEnv(t, withOpts(collections.WithExternalBases(collections.ExternalBases{MDBList: ext.URL, MDBListPageSize: 2})))
	want := []string{"Wings", "Underworld", "7th Heaven", "Two Arabian Knights"}
	imdb := []string{"tt0018578", "tt0018526", "tt0018379", "tt0018515"}
	for i, id := range []int64{28966, 42565, 82474, 102384} {
		title := core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: want[i],
			IDs: core.IDs{TMDB: id, IMDB: imdb[i]}, Year: 1927, Released: time.Date(1927, 8, 12, 0, 0, 0, 0, time.UTC)}
		if err := e.cat.UpsertTitle(e.ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	sp := spec("Oscar Winners", "movie", []core.CollectionSource{{
		Kind: "mdblist", URL: "https://mdblist.com/lists/atalante421/oscar-winners?sort=srank&sortorder=desc&limit=1&offset=99",
	}})
	sp.Sort = "source"
	preview, err := e.svc.Preview(e.ctx, sp, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got := titlesOf(preview); !slices.Equal(got, want) {
		t.Fatalf("console preview order = %v, want %v (warnings: %v)", got, want, preview.Warnings)
	}
	created, err := e.svc.CreateSpec(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	key := core.SmartKey(mustInt(t, created.ID))
	checkOrder := func(surface string, titles []core.Title) {
		t.Helper()
		var got []string
		for _, title := range titles {
			got = append(got, title.Title)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s order = %v, want %v", surface, got, want)
		}
	}
	page, err := e.svc.Items(e.ctx, owner, key, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	checkOrder("collection children", page.Items)
	row, err := e.svc.LayoutRow(e.ctx, owner, core.HubContext{}, created.ID)
	if err != nil || row == nil {
		t.Fatalf("home row = %v, err = %v", row, err)
	}
	checkOrder("home row", row.Hub.Items)
}

func TestMDBListPaginationAndPartialErrors(t *testing.T) {
	var rateLimitedCalls int
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		offset := q.Get("offset")
		switch r.URL.Path {
		case "/lists/bob/paged/json":
			// Page size is 2 in test. Page 1 returns 2 items; page 2 overlaps 1 item and adds 1; page 3 returns 1 item (< limit) and terminates.
			switch offset {
			case "0":
				fmt.Fprint(w, `[{"id":101,"title":"Space Saga","mediatype":"movie","release_year":1977},
					{"id":104,"title":"Cyborg Hunter","mediatype":"movie","release_year":1982}]`)
			case "2":
				fmt.Fprint(w, `[{"id":104,"title":"Cyborg Hunter","mediatype":"movie","release_year":1982},
					{"id":108,"title":"Knight Returns","mediatype":"movie","release_year":2008}]`)
			case "4":
				fmt.Fprint(w, `[{"id":509,"title":"Space Show","mediatype":"show","release_year":2013}]`)
			default:
				t.Errorf("unexpected offset %q for paged list", offset)
				fmt.Fprint(w, `[]`)
			}
		case "/lists/bob/repeated/json":
			// Upstream ignores offset and repeats the same full page forever.
			fmt.Fprint(w, `[{"id":101,"title":"Space Saga","mediatype":"movie","release_year":1977},
				{"id":104,"title":"Cyborg Hunter","mediatype":"movie","release_year":1982}]`)
		case "/lists/bob/flaky/json":
			if offset == "0" {
				fmt.Fprint(w, `[{"id":101,"title":"Space Saga","mediatype":"movie","release_year":1977},
					{"id":104,"title":"Cyborg Hunter","mediatype":"movie","release_year":1982}]`)
				return
			}
			http.Error(w, "upstream gateway error", http.StatusBadGateway)
		case "/lists/bob/ratelimited/json":
			rateLimitedCalls++
			if offset == "0" {
				fmt.Fprint(w, `[{"id":101,"title":"Space Saga","mediatype":"movie","release_year":1977},
					{"id":104,"title":"Cyborg Hunter","mediatype":"movie","release_year":1982}]`)
				return
			}
			w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", time.Now().Add(2*time.Minute).Unix()))
			http.Error(w, "too many requests", http.StatusTooManyRequests)
		case "/lists/bob/exact/json":
			// 24 items at pageSize=2 takes 12 full pages + 1 empty probe (> old 10-page cap)
			// and matches MDBListMaxItems=24 exactly with no incomplete warning.
			var off int
			fmt.Sscanf(offset, "%d", &off)
			if off >= 24 {
				fmt.Fprint(w, `[]`)
				return
			}
			if off == 22 {
				fmt.Fprint(w, `[{"id":108,"title":"Knight Returns","mediatype":"movie","release_year":2008},{"id":509,"title":"Space Show","mediatype":"show","release_year":2013}]`)
				return
			}
			id1 := 10000 + off + 1
			id2 := 10000 + off + 2
			fmt.Fprintf(w, `[{"id":%d,"title":"Film %d","mediatype":"movie","release_year":2000},{"id":%d,"title":"Film %d","mediatype":"movie","release_year":2000}]`,
				id1, id1, id2, id2)
		case "/lists/bob/overflow/json":
			// Returns 2 new items on every page beyond MDBListMaxItems=24.
			var off int
			fmt.Sscanf(offset, "%d", &off)
			id1 := 20000 + off + 1
			id2 := 20000 + off + 2
			fmt.Fprintf(w, `[{"id":%d,"title":"Film %d","mediatype":"movie","release_year":2000},{"id":%d,"title":"Film %d","mediatype":"movie","release_year":2000}]`,
				id1, id1, id2, id2)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ext.Close()

	bases := collections.ExternalBases{MDBList: ext.URL, MDBListPageSize: 2, MDBListMaxItems: 24}
	e := newEnv(t, withOpts(collections.WithExternalBases(bases), collections.WithUserAgent("Ether/test")))
	preview := func(listURL string) *core.CollectionPreview {
		t.Helper()
		sp := spec("mdblist-test", "mixed", []core.CollectionSource{{Kind: "mdblist", URL: listURL}})
		sp.Sort, sp.SortDesc = "source", false
		p, err := e.svc.Preview(e.ctx, sp, 60)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. Multi-page pagination with boundary deduplication and natural termination.
	paged := preview("https://mdblist.com/lists/bob/paged")
	if got := strings.Join(titlesOf(paged), ","); got != "Space Saga,Cyborg Hunter,Knight Returns,Space Show" {
		t.Fatalf("paged mdblist: got %q, warnings=%v", got, paged.Warnings)
	}
	if len(paged.Warnings) != 0 {
		t.Fatalf("paged mdblist unexpected warnings: %v", paged.Warnings)
	}

	// 2. Repeated page (upstream ignores offset) produces an explicit incomplete warning.
	rep := preview("https://mdblist.com/lists/bob/repeated")
	if got := strings.Join(titlesOf(rep), ","); got != "Space Saga,Cyborg Hunter" {
		t.Fatalf("repeated mdblist items: got %q", got)
	}
	if !strings.Contains(strings.Join(rep.Warnings, " "), "repeated prior items") {
		t.Fatalf("repeated mdblist should report incomplete warning, got %v", rep.Warnings)
	}

	// 3. Page > 1 failure retains page 1 items and reports incomplete warning.
	flaky := preview("https://mdblist.com/lists/bob/flaky")
	if got := strings.Join(titlesOf(flaky), ","); got != "Space Saga,Cyborg Hunter" {
		t.Fatalf("flaky mdblist items: got %q", got)
	}
	if !strings.Contains(strings.Join(flaky.Warnings, " "), "incomplete: page 2 failed") {
		t.Fatalf("flaky mdblist should report page 2 failure warning, got %v", flaky.Warnings)
	}

	// 4. Exact-cap list spanning >10 pages completes without an incomplete warning.
	exact := preview("https://mdblist.com/lists/bob/exact")
	if got := strings.Join(titlesOf(exact), ","); got != "Knight Returns,Space Show" {
		t.Fatalf("exact-cap mdblist items: got %q, warnings=%v", got, exact.Warnings)
	}
	if strings.Contains(strings.Join(exact.Warnings, " "), "incomplete") {
		t.Fatalf("exact-cap mdblist should not report incomplete warning, got %v", exact.Warnings)
	}

	// 5. Exceeding the item cap reports an explicit incomplete warning.
	overflow := preview("https://mdblist.com/lists/bob/overflow")
	if !strings.Contains(strings.Join(overflow.Warnings, " "), "exceeds 24 items") {
		t.Fatalf("overflow mdblist should report item cap warning, got %v", overflow.Warnings)
	}

	// 6. Rate limit (HTTP 429) on page > 1 stops paging and retains earlier items.
	limited := preview("https://mdblist.com/lists/bob/ratelimited")
	if got := strings.Join(titlesOf(limited), ","); got != "Space Saga,Cyborg Hunter" {
		t.Fatalf("rate-limited mdblist items: got %q", got)
	}
	if !strings.Contains(strings.Join(limited.Warnings, " "), "too many requests") {
		t.Fatalf("rate-limited mdblist should report rate-limit warning, got %v", limited.Warnings)
	}
	if rateLimitedCalls != 2 {
		t.Fatalf("rate-limited mdblist made %d requests, want 2 (stop immediately on 429)", rateLimitedCalls)
	}
}

func TestMDBListDefaultPageSizeOver1000Items(t *testing.T) {
	var requests []string
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/lists/bob/large/json" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		requests = append(requests, q.Get("limit")+":"+q.Get("offset"))
		var off, lim int
		fmt.Sscanf(q.Get("offset"), "%d", &off)
		fmt.Sscanf(q.Get("limit"), "%d", &lim)
		const total = 1617
		if off >= total {
			fmt.Fprint(w, `[]`)
			return
		}
		end := off + lim
		if end > total {
			end = total
		}
		var b strings.Builder
		b.WriteByte('[')
		for i := off; i < end; i++ {
			if i > off {
				b.WriteByte(',')
			}
			switch i {
			case 0:
				b.WriteString(`{"id":101,"title":"Space Saga","mediatype":"movie","release_year":1977}`)
			case total - 1:
				b.WriteString(`{"id":108,"title":"Knight Returns","mediatype":"movie","release_year":2008}`)
			default:
				fmt.Fprintf(&b, `{"id":%d,"title":"Film %d","mediatype":"movie","release_year":2000}`, 50000+i, i)
			}
		}
		b.WriteByte(']')
		fmt.Fprint(w, b.String())
	}))
	defer ext.Close()

	e := newEnv(t, withOpts(
		collections.WithExternalBases(collections.ExternalBases{MDBList: ext.URL}),
		collections.WithUserAgent("Ether/test"),
	))
	sp := spec("mdblist-large", "mixed", []core.CollectionSource{{Kind: "mdblist", URL: "https://mdblist.com/lists/bob/large"}})
	sp.Sort, sp.SortDesc = "source", false
	p, err := e.svc.Preview(e.ctx, sp, 60)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(p.Warnings, " "), "incomplete") {
		t.Fatalf("1617-item mdblist unexpected incomplete warning: %v", p.Warnings)
	}
	if got := strings.Join(titlesOf(p), ","); got != "Space Saga,Knight Returns" {
		t.Fatalf("1617-item mdblist matched titles = %q, want both first and last page matches", got)
	}
	if got := strings.Join(requests, ","); got != "1000:0,1000:1000" {
		t.Fatalf("1617-item mdblist requests = %q, want 1000:0,1000:1000", got)
	}
}

// fakeLLM replays canned replies.
type fakeLLM struct {
	enabled bool
	replies []string
	mu      sync.Mutex
	calls   [][]llm.Message
}

func (f *fakeLLM) Enabled() bool { return f.enabled }

func (f *fakeLLM) Chat(ctx context.Context, msgs []llm.Message, jsonMode bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, msgs)
	if len(f.replies) == 0 {
		return "", errors.New("no more replies")
	}
	r := f.replies[0]
	f.replies = f.replies[1:]
	return r, nil
}

func TestGenerateDraftsResolvesAndValidates(t *testing.T) {
	reply := "Sure! Here you go:\n```json\n" + `{
	  "spec": {
	    "name": "80s Sci-Fi Critics Loved",
	    "description": "Science fiction from the 1980s under two hours.",
	    "mediaType": "movie",
	    "sources": [{"kind": "catalog"}, {"kind": "tmdbKeyword", "label": "time loop"}, {"kind": "letterboxdList", "url": "https://evil.example"}],
	    "match": "all",
	    "rules": [
	      {"field": "genre", "op": "is", "value": "Science Fiction"},
	      {"field": "decade", "op": "=", "value": 1980},
	      {"field": "runtime", "op": "<=", "value": 120},
	      {"field": "rating", "op": "gte", "value": 7.5},
	      {"field": "keyword", "op": "in", "value": ["time loop"]},
	      {"field": "vibes", "op": "is", "value": "rad"}
	    ],
	    "sort": "rating",
	    "limit": 50
	  },
	  "explanation": "Sci-fi genre, the 1980s, runtime at most 120 minutes and a high rating."
	}` + "\n```"
	f := &fakeLLM{enabled: true, replies: []string{reply}}
	e := newEnv(t, withOpts(collections.WithLLM(f)))
	sp, explanation, err := e.svc.Generate(e.ctx, "80s sci-fi under 2 hours that critics loved", "")
	if err != nil {
		t.Fatal(err)
	}
	if sp.Name != "80s Sci-Fi Critics Loved" || sp.MediaType != "movie" || sp.Sort != "rating" || sp.Limit != 50 || !sp.SortDesc {
		t.Fatalf("spec: %+v", sp)
	}
	if len(sp.Rules) != 6 {
		t.Fatalf("expected the invalid rule to be replaced by a votes condition: %+v", sp.Rules)
	}
	if votes := sp.Rules[4]; votes.Field != "votes" || votes.Op != "gte" || string(votes.Value) != "100" {
		t.Fatalf("expected at least 100 votes alongside the rating: %+v", votes)
	}
	if sp.Rules[1].Op != "is" || sp.Rules[2].Op != "lte" {
		t.Fatalf("ops not normalised: %+v", sp.Rules)
	}
	if !strings.Contains(string(sp.Rules[5].Value), `"id":1002`) {
		t.Fatalf("keyword not resolved to a TMDB id: %s", sp.Rules[5].Value)
	}
	if len(sp.Sources) != 2 || sp.Sources[1].ID != 1002 {
		t.Fatalf("sources: %+v", sp.Sources)
	}
	if !strings.Contains(explanation, "runtime") || !strings.Contains(explanation, "Dropped") {
		t.Fatalf("explanation: %q", explanation)
	}
	if err := collections.Validate(sp); err != nil {
		t.Fatalf("generated spec invalid: %v", err)
	}
	if _, err := e.svc.Preview(e.ctx, *sp, 10); err != nil {
		t.Fatalf("generated spec does not preview: %v", err)
	}
	if !strings.Contains(f.calls[0][0].Content, "JSON") || !strings.Contains(f.calls[0][1].Content, "critics loved") {
		t.Fatalf("prompt: %+v", f.calls[0])
	}
}

func TestGenerateRetriesMalformedOutputAndReportsFailures(t *testing.T) {
	good, _ := json.Marshal(map[string]any{"spec": map[string]any{"name": "Cosy", "mediaType": "movie",
		"rules": []map[string]any{{"field": "genre", "op": "in", "value": []string{"Comedy", "Family"}}}}, "explanation": "comfy"})
	f := &fakeLLM{enabled: true, replies: []string{"I think you would enjoy some films!", string(good)}}
	e := newEnv(t, withOpts(collections.WithLLM(f)))
	sp, _, err := e.svc.Generate(e.ctx, "something cosy", "show")
	if err != nil {
		t.Fatal(err)
	}
	if sp.Name != "Cosy" || sp.MediaType != "show" || len(f.calls) != 2 {
		t.Fatalf("retry: %+v calls=%d", sp, len(f.calls))
	}
	if !strings.Contains(f.calls[1][len(f.calls[1])-1].Content, "could not be used") {
		t.Fatalf("retry prompt: %+v", f.calls[1])
	}

	bad := &fakeLLM{enabled: true, replies: []string{"nope", `{"spec": {"description": "no name"}}`}}
	e2 := newEnv(t, withOpts(collections.WithLLM(bad)))
	_, _, err = e2.svc.Generate(e2.ctx, "anything", "")
	var up interface{ Upstream() bool }
	if !errors.As(err, &up) {
		t.Fatalf("want an upstream error, got %v", err)
	}

	off := newEnv(t, withOpts(collections.WithLLM(&fakeLLM{enabled: false})))
	_, _, err = off.svc.Generate(off.ctx, "anything", "")
	var nc interface{ NotConfigured() bool }
	if !errors.As(err, &nc) || !errors.Is(err, collections.ErrLLMDisabled) {
		t.Fatalf("disabled: %v", err)
	}
	none := newEnv(t)
	if _, _, err := none.svc.Generate(none.ctx, "x", ""); !errors.Is(err, collections.ErrLLMDisabled) {
		t.Fatalf("no llm: %v", err)
	}
}

func TestLookupsAndFacets(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		kind, q string
		want    string
	}{
		{"keyword", "twist", "plot twist"},
		{"company", "pix", "Pixar"},
		{"person", "Christopher Nolan", "Christopher Nolan"},
		{"collection", "saga", "Space Saga Collection"},
		{"network", "netf", "Netflix"},
		{"network", "174", "AMC"},
		{"watchProvider", "disney", "Disney Plus"},
		{"keyword", "1005", "dream"},
	}
	for _, c := range cases {
		res, err := e.svc.Lookup(e.ctx, c.kind, c.q, "")
		if err != nil {
			t.Fatalf("%s %q: %v", c.kind, c.q, err)
		}
		if len(res) == 0 || res[0].Name != c.want {
			t.Fatalf("%s %q: %+v", c.kind, c.q, res)
		}
	}
	if res, _ := e.svc.Lookup(e.ctx, "watchProvider", "", "GB"); len(res) != len(providerList) || res[0].Subtitle != "GB" || res[0].ImagePath == "" {
		t.Fatalf("all providers: %+v", res)
	}
	if _, err := e.svc.Lookup(e.ctx, "studio", "x", ""); err == nil {
		t.Fatal("unknown lookup kind accepted")
	}
	langs, err := e.svc.Facets(e.ctx, core.TypeMovie, "language")
	if err != nil {
		t.Fatal(err)
	}
	foundKo := false
	for _, v := range langs {
		if v.Key == "ko" && v.Title == "Korean" && v.Count == 1 {
			foundKo = true
		}
	}
	if !foundKo {
		t.Fatalf("language facet: %+v", langs)
	}
	countries, err := e.svc.Facets(e.ctx, "", "country")
	if err != nil {
		t.Fatal(err)
	}
	se := 0
	for _, v := range countries {
		if v.Key == "SE" {
			se = v.Count
			if v.Title != "Sweden" {
				t.Fatalf("country title: %+v", v)
			}
		}
	}
	if se != 2 { // a film stored by name and a show stored by code merge
		t.Fatalf("country facet: %+v", countries)
	}
	if _, err := e.svc.Facets(e.ctx, core.TypeMovie, "mood"); err == nil {
		t.Fatal("unknown facet accepted")
	}
	genres, err := e.svc.Facets(e.ctx, core.TypeMovie, "genre")
	if err != nil || len(genres) == 0 {
		t.Fatalf("genre facet: %v %v", genres, err)
	}
	ratings, err := e.svc.Facets(e.ctx, core.TypeMovie, "contentRating")
	if err != nil {
		t.Fatalf("contentRating facet: %v", err)
	}
	// One value per age level, mildest first, then "Not rated"; each lists
	// its equivalent labels so film and TV ratings are one choice.
	var keys []string
	for _, v := range ratings {
		keys = append(keys, v.Key)
	}
	if strings.Join(keys, ",") != "G,PG,PG-13,R,NC-17,NR" {
		t.Fatalf("contentRating levels %v", keys)
	}
	if ratings[1].Title != "PG · TV-PG · TV-Y7" || !slices.Contains(ratings[1].Labels, "TV-PG") || !slices.Contains(ratings[1].Labels, "gb/PG") || !slices.Contains(ratings[1].Labels, "de/6") {
		t.Fatalf("PG level %+v", ratings[1])
	}
	var sawTVPG bool
	for _, v := range ratings {
		for _, label := range v.Labels {
			if label == "TV-PG" {
				sawTVPG = true
			}
		}
	}
	if !sawTVPG {
		t.Fatal("PG level did not list TV-PG")
	}
	items, err := e.svc.SearchTitles(e.ctx, "Dream", core.TypeMovie, 5)
	if err != nil || len(items) == 0 || items[0].Title != "Dream Heist" {
		t.Fatalf("search: %+v %v", items, err)
	}
	d, err := e.svc.TitleDetail(e.ctx, core.MovieKey(107))
	if err != nil || d.Title != "Dream Heist" {
		t.Fatalf("detail: %+v %v", d, err)
	}
}
