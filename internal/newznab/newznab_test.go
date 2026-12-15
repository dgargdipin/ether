package newznab

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const fakeNZB = `<?xml version="1.0"?><nzb><file poster="a" date="1" subject="x"><groups><group>alt.binaries.test</group></groups><segments><segment bytes="10" number="1">m1@test</segment></segments></file></nzb>`

func TestPluginReleaseIndexerFromLegacyDownload(t *testing.T) {
	m := NewManager(nil, []config.Indexer{
		{ID: "test-indexer", Name: "Test indexer", URL: "https://indexer.example", Enabled: true},
	}, Options{})
	t.Cleanup(m.Close)

	id, name := m.PluginReleaseIndexer(t.Context(), core.Release{
		Protocol: core.ProtocolUsenet,
		NZBURL:   "https://indexer.example/api?t=get&id=release",
	})
	if id != "test-indexer" || name != "Test indexer" {
		t.Fatalf("indexer = (%q, %q), want the configured indexer", id, name)
	}
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) now() time.Time      { f.mu.Lock(); defer f.mu.Unlock(); return f.t }
func (f *fakeClock) add(d time.Duration) { f.mu.Lock(); f.t = f.t.Add(d); f.mu.Unlock() }

type fakeIndexer struct {
	mu      sync.Mutex
	mode    string // "", "badkey", "limit", "json", "emptyimdb"
	hits    map[string]int
	nzbHits int
	gzipNZB bool
	server  *httptest.Server
}

func loadFixture(t *testing.T, name, base string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "{{BASE}}", base)
}

func newFakeIndexer(t *testing.T, mode string) *fakeIndexer {
	t.Helper()
	f := &fakeIndexer{mode: mode, hits: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f.mu.Lock()
		f.hits[q.Get("t")]++
		f.mu.Unlock()
		base := "http://" + r.Host
		switch f.mode {
		case "badkey":
			fmt.Fprint(w, `<?xml version="1.0"?><error code="100" description="Incorrect user credentials"/>`)
			return
		case "limit":
			fmt.Fprint(w, `<?xml version="1.0"?><error code="500" description="Request limit reached"/>`)
			return
		}
		switch q.Get("t") {
		case "caps":
			fmt.Fprint(w, loadFixture(t, "caps.xml", base))
		case "movie":
			if f.mode == "emptyimdb" && q.Get("imdbid") != "" {
				fmt.Fprint(w, `<rss version="2.0"><channel></channel></rss>`)
				return
			}
			fmt.Fprint(w, loadFixture(t, "movie.xml", base))
		case "tvsearch":
			fmt.Fprint(w, loadFixture(t, "tv.xml", base))
		case "search":
			if f.mode == "json" {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"rss":{"channel":{"item":[{"title":"The.Signal.1999.1080p.BluRay.x264-GRP","guid":"json-1","link":%q,"pubDate":"Mon, 02 Jan 2023 15:04:05 +0000","enclosure":{"@attributes":{"url":%q,"length":"8000000000"}},"attr":[{"@attributes":{"name":"size","value":"8000000000"}},{"@attributes":{"name":"grabs","value":"9"}}]}]}}}`, base+"/nzb?id=json-1", base+"/nzb?id=json-1")
				return
			}
			fmt.Fprint(w, loadFixture(t, "movie.xml", base))
		case "get":
			fmt.Fprint(w, fakeNZB)
		default:
			fmt.Fprint(w, `<rss version="2.0"><channel></channel></rss>`)
		}
	})
	mux.HandleFunc("/nzb", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.nzbHits++
		gz := f.gzipNZB
		f.mu.Unlock()
		if gz {
			var buf bytes.Buffer
			gw := gzip.NewWriter(&buf)
			gw.Write([]byte(fakeNZB))
			gw.Close()
			w.Write(buf.Bytes())
			return
		}
		fmt.Fprint(w, fakeNZB)
	})
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeIndexer) hitsFor(t string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[t]
}

func testConfig(url string) config.Indexer {
	return config.Indexer{ID: "idx1", Name: "Fake", URL: url, APIKey: "secret", Enabled: true}
}

func TestSearchMovieByIMDB(t *testing.T) {
	f := newFakeIndexer(t, "")
	c := New(testConfig(f.server.URL), nil, Options{})
	res, err := c.Search(context.Background(), core.SearchRequest{
		Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093"}, Title: "The Signal", Year: 1999,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 2 {
		t.Fatalf("got %d results %+v", len(res), res)
	}
	var main *core.Release
	for i := range res {
		if res[i].GUID == "guid-matrix-1080" {
			main = &res[i]
		}
		if res[i].GUID == "guid-matrix-720" && !res[i].Password {
			t.Error("password flag not parsed")
		}
	}
	if main == nil || main.Size != 8000000000 || main.Grabs != 42 || main.Category != 2040 || main.Info.Height != 1080 || main.ID == "" {
		t.Fatalf("bad release %+v", main)
	}
	if f.hitsFor("movie") != 1 {
		t.Errorf("movie hits = %d", f.hitsFor("movie"))
	}
}

func TestSearchFallbackToTMDB(t *testing.T) {
	f := newFakeIndexer(t, "emptyimdb")
	c := New(testConfig(f.server.URL), nil, Options{})
	res, err := c.Search(context.Background(), core.SearchRequest{
		Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093", TMDB: 603}, Title: "The Signal", Year: 1999,
	})
	if err != nil || len(res) != 2 {
		t.Fatalf("res=%d err=%v", len(res), err)
	}
	if f.hitsFor("movie") != 2 {
		t.Errorf("expected imdb+tmdb attempts, movie hits=%d", f.hitsFor("movie"))
	}
}

func TestSearchTV(t *testing.T) {
	f := newFakeIndexer(t, "")
	c := New(testConfig(f.server.URL), nil, Options{})
	res, err := c.Search(context.Background(), core.SearchRequest{
		Type: core.TypeEpisode, IDs: core.IDs{TVDB: 81189}, Title: "Boundary Bay", Season: 1, Episode: 1,
	})
	if err != nil || len(res) != 1 || res[0].Info.Episodes[0] != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestSearchJSON(t *testing.T) {
	f := newFakeIndexer(t, "json")
	c := New(testConfig(f.server.URL), nil, Options{})
	res, err := c.Search(context.Background(), core.SearchRequest{Type: core.TypeMovie, Title: "The Signal"})
	if err != nil || len(res) != 1 || res[0].Grabs != 9 || res[0].Size != 8000000000 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestErrorMapping(t *testing.T) {
	f := newFakeIndexer(t, "limit")
	c := New(testConfig(f.server.URL), nil, Options{})
	_, err := c.Search(context.Background(), core.SearchRequest{Type: core.TypeMovie, Title: "X"})
	if !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("err=%v want budget", err)
	}
	f2 := newFakeIndexer(t, "badkey")
	err = Test(context.Background(), testConfig(f2.server.URL), config.ClientIdentity{})
	if err == nil || !strings.Contains(err.Error(), "incorrect API key") {
		t.Fatalf("Test err=%v", err)
	}
}

func TestCapsAndTestOK(t *testing.T) {
	f := newFakeIndexer(t, "")
	if err := Test(context.Background(), testConfig(f.server.URL), config.ClientIdentity{}); err != nil {
		t.Fatal(err)
	}
	c := New(testConfig(f.server.URL), nil, Options{})
	caps, err := c.Caps(context.Background())
	if err != nil || !caps.MovieAvail || !caps.TVAvail || caps.LimitMax != 100 {
		t.Fatalf("caps=%+v err=%v", caps, err)
	}
	// Second call served from cache: only one caps hit for this client
	// (plus one from Test above = 2 total).
	if _, err := c.Caps(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.hitsFor("caps") != 2 {
		t.Errorf("caps hits=%d want 2", f.hitsFor("caps"))
	}
}

func TestBudgetsDayBoundary(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	clock := &fakeClock{t: time.Date(2024, 5, 1, 23, 0, 0, 0, time.UTC)}
	f := newFakeIndexer(t, "")
	cfg := testConfig(f.server.URL)
	cfg.DailyLimit = 3 // caps(1) + search(1) + search(1)
	c := New(cfg, db, Options{Now: clock.now, SearchCacheTTL: -1})
	for _, title := range []string{"One", "Two"} {
		if _, err := c.Search(ctx, core.SearchRequest{Type: core.TypeMovie, Title: title}); err != nil {
			t.Fatalf("search %s: %v", title, err)
		}
	}
	_, err = c.Search(ctx, core.SearchRequest{Type: core.TypeMovie, Title: "Three"})
	if !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("third err=%v want budget", err)
	}
	rem, err := c.Remaining(ctx)
	if err != nil || rem.HitsRemaining != 0 || rem.HitsUsed != 3 {
		t.Fatalf("remaining %+v err=%v", rem, err)
	}
	// Cross UTC midnight: budget resets (caps may be re-fetched from DB cache).
	clock.add(2 * time.Hour)
	rem, _ = c.Remaining(ctx)
	if rem.HitsUsed != 0 || rem.HitsRemaining != 3 {
		t.Fatalf("after midnight %+v", rem)
	}
	if _, err := c.Search(ctx, core.SearchRequest{Type: core.TypeMovie, Title: "Three"}); err != nil {
		t.Fatalf("search after midnight: %v", err)
	}
}

func TestResultCacheTTL(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	clock := &fakeClock{t: time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)}
	f := newFakeIndexer(t, "")
	c := New(testConfig(f.server.URL), db, Options{Now: clock.now, SearchCacheTTL: time.Hour})
	req := core.SearchRequest{Type: core.TypeMovie, Title: "The Signal", Year: 1999}
	if _, err := c.Search(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Search(ctx, req); err != nil {
		t.Fatal(err)
	}
	if f.hitsFor("search") != 1 {
		t.Fatalf("search hits=%d want 1 (cached)", f.hitsFor("search"))
	}
	clock.add(2 * time.Hour)
	if _, err := c.Search(ctx, req); err != nil {
		t.Fatal(err)
	}
	if f.hitsFor("search") != 2 {
		t.Fatalf("search hits=%d want 2 after TTL", f.hitsFor("search"))
	}
}

func TestFetchNZBGzipAndVaultReuse(t *testing.T) {
	f := newFakeIndexer(t, "")
	f.gzipNZB = true
	cfg := testConfig(f.server.URL)
	cfg.DailyGrabs = 1
	c := New(cfg, nil, Options{Vault: &testVault{}})
	r := core.Release{ID: "abc123", GUID: "g1", Indexer: "Fake", Name: "X", NZBURL: f.server.URL + "/nzb?id=g1"}
	b, err := c.FetchNZB(context.Background(), r)
	if err != nil || string(b) != fakeNZB {
		t.Fatalf("b=%q err=%v", b, err)
	}
	// The vault serves the replay after the grab allowance is spent.
	b, err = c.FetchNZB(context.Background(), r)
	if err != nil || string(b) != fakeNZB {
		t.Fatalf("second b=%q err=%v", b, err)
	}
}

func TestFetchNZBTooLarge(t *testing.T) {
	f := newFakeIndexer(t, "")
	c := New(testConfig(f.server.URL), nil, Options{MaxNZBBytes: 10})
	r := core.Release{ID: "x", NZBURL: f.server.URL + "/nzb?id=1"}
	if _, err := c.FetchNZB(context.Background(), r); err == nil {
		t.Fatal("expected size error")
	}
}

func TestManagerMergeDedupeSkipExhausted(t *testing.T) {
	ctx := context.Background()
	f1 := newFakeIndexer(t, "")
	f2 := newFakeIndexer(t, "")
	cfg1 := testConfig(f1.server.URL)
	cfg1.ID, cfg1.Name, cfg1.Priority = "a", "A", 1
	cfg2 := testConfig(f2.server.URL)
	cfg2.ID, cfg2.Name, cfg2.Priority, cfg2.DailyLimit = "b", "B", 2, 1
	m := NewManager(nil, []config.Indexer{cfg1, cfg2}, Options{SearchCacheTTL: -1})
	// Exhaust B.
	for _, cl := range m.Clients() {
		if cl.Name() == "B" {
			if err := cl.reserve(ctx, "hit"); err != nil {
				t.Fatal(err)
			}
		}
	}
	res, err := m.Search(ctx, core.SearchRequest{Type: core.TypeMovie, Title: "The Signal"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 2 {
		t.Fatalf("merged=%d want 2", len(res))
	}
	if f2.hitsFor("search") != 0 {
		t.Error("exhausted indexer was queried")
	}
	// Re-enable B with no limit via Reload; both return same releases,
	// dedupe keeps 2.
	cfg2.DailyLimit = 0
	m.Reload([]config.Indexer{cfg1, cfg2})
	// Fresh clients cached searches under -1 TTL? cache disabled, fine,
	// but A kept its caps cache. New search with a different title text path.
	res, err = m.Search(ctx, core.SearchRequest{Type: core.TypeMovie, Title: "The Signal"})
	if err != nil || len(res) != 2 {
		t.Fatalf("after reload res=%d err=%v", len(res), err)
	}
	// FetchNZB routes by indexer name.
	r := res[0]
	b, err := m.FetchNZB(ctx, r)
	if err != nil || string(b) != fakeNZB {
		t.Fatalf("manager fetch err=%v", err)
	}
}

func TestParallelRescueBurstFindsObscureAliasAndSeasonPack(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("t") {
		case "caps":
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="q,tvdbid,season,ep"/></searching></caps>`)
		default:
			// Only the season-pack query ("Show Name S02") has a release;
			// tvdbid and S02E07 return empty feeds.
			if q.Get("q") == "Show Name S02" {
				fmt.Fprint(w, `<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel><item><title>Show.Name.S02.COMPLETE.1080p.BluRay.x264-GRP</title><guid>pack-s02</guid><link>magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567</link><size>12000000000</size></item></channel></rss>`)
				return
			}
			fmt.Fprint(w, `<rss version="2.0"><channel></channel></rss>`)
		}
	}))
	defer srv.Close()
	cfg := testConfig(srv.URL)
	cfg.Protocol = "torrent"
	c := New(cfg, nil, Options{SearchCacheTTL: -1})
	res, err := c.Search(context.Background(), core.SearchRequest{
		Type: core.TypeEpisode, IDs: core.IDs{TVDB: 999}, Title: "Show Name", Season: 2, Episode: 7,
	})
	if err != nil || len(res) != 1 || !res[0].Info.FullSeason {
		t.Fatalf("season pack fallback: got %+v err=%v", res, err)
	}
}

func TestSearchAnimeCourFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("t") {
		case "caps":
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="q,tmdbid,season,ep"/></searching></caps>`)
		default:
			if q.Get("q") == "Eighty-Six S01 Part 2 01" {
				fmt.Fprint(w, `<rss version="2.0"><channel><item><title>[SubsPlease] Eighty-Six S01 Part 2 - 01 (1080p).mkv</title><guid>cour-ep1</guid><link>http://example.com/1.nzb</link><size>1400000000</size></item></channel></rss>`)
				return
			}
			fmt.Fprint(w, `<rss version="2.0"><channel></channel></rss>`)
		}
	}))
	defer srv.Close()
	c := New(testConfig(srv.URL), nil, Options{SearchCacheTTL: -1})
	res, err := c.Search(context.Background(), core.SearchRequest{
		Type: core.TypeEpisode, IDs: core.IDs{TMDB: 1000}, Title: "Eighty-Six", Season: 1, Episode: 13, Cour: 2, CourEpisode: 1, Anime: true,
	})
	if err != nil || len(res) != 1 || res[0].Info.Cour != 2 || len(res[0].Info.Episodes) != 1 || res[0].Info.Episodes[0] != 1 {
		t.Fatalf("cour search fallback: got %+v err=%v", res, err)
	}
}

func TestSearchAnimeCourTVDBSeason(t *testing.T) {
	var queriesMu sync.Mutex
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("t") {
		case "caps":
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="q,tvdbid,tmdbid,season,ep"/></searching></caps>`)
		default:
			queriesMu.Lock()
			queries = append(queries, fmt.Sprintf("t=%s|tvdb=%s|tmdb=%s|s=%s|ep=%s|q=%s",
				q.Get("t"), q.Get("tvdbid"), q.Get("tmdbid"), q.Get("season"), q.Get("ep"), q.Get("q")))
			queriesMu.Unlock()
			fmt.Fprint(w, `<rss version="2.0"><channel></channel></rss>`)
		}
	}))
	defer srv.Close()
	cfg := testConfig(srv.URL)
	cfg.Protocol = "torrent"
	c := New(cfg, nil, Options{SearchCacheTTL: -1})
	_, err := c.Search(context.Background(), core.SearchRequest{
		Type:   core.TypeEpisode,
		IDs:    core.IDs{TMDB: 237150, TVDB: 434704},
		Title:  "Tensei Kizoku",
		Season: 1, Episode: 25,
		Cour: 3, CourEpisode: 1,
		CourTVDBSeason: 3, CourTVDBEpisode: 1,
		Anime: true,
	})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	want := []string{
		"t=tvsearch|tvdb=434704|tmdb=|s=3|ep=1|q=",
		"t=tvsearch|tvdb=|tmdb=237150|s=1|ep=25|q=",
		"t=search|tvdb=|tmdb=|s=|ep=|q=Tensei Kizoku S01E25",
		"t=search|tvdb=|tmdb=|s=|ep=|q=Tensei Kizoku S03E01",
		"t=search|tvdb=|tmdb=|s=|ep=|q=Tensei Kizoku 3rd Season - 01",
		"t=search|tvdb=|tmdb=|s=|ep=|q=Tensei Kizoku 25",
		"t=search|tvdb=|tmdb=|s=|ep=|q=Tensei Kizoku S01 Part 3 01",
		"t=search|tvdb=|tmdb=|s=|ep=|q=Tensei Kizoku Part 3 01",
		"t=tvsearch|tvdb=434704|tmdb=|s=3|ep=|q=",
		"t=search|tvdb=|tmdb=|s=|ep=|q=Tensei Kizoku S03",
		"t=search|tvdb=|tmdb=|s=|ep=|q=Tensei Kizoku 3rd Season",
	}
	gotSet := map[string]bool{}
	queriesMu.Lock()
	defer queriesMu.Unlock()
	for _, q := range queries {
		gotSet[q] = true
	}
	for _, wq := range want {
		if !gotSet[wq] {
			t.Errorf("missing expected query %q in %v", wq, queries)
		}
	}
	if gotSet["t=tvsearch|tvdb=434704|tmdb=|s=1|ep=25|q="] {
		t.Fatalf("sent TMDB season/ep to tvdbid tvsearch: %v", queries)
	}
}

func TestResolveArrURLSelectsDownloadPathPrefix(t *testing.T) {
	indexer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(fakeNZB))
	}))
	t.Cleanup(indexer.Close)
	m := NewManager(nil, []config.Indexer{
		{ID: "first", Name: "First", URL: indexer.URL + "/1", Enabled: true},
		{ID: "second", Name: "Second", URL: indexer.URL + "/2/api", Enabled: true},
	}, Options{})
	t.Cleanup(m.Close)
	release, _, err := m.ResolveArrURL(t.Context(), indexer.URL+"/2/download?id=release", "Movie.2020", core.ProtocolUsenet)
	if err != nil {
		t.Fatal(err)
	}
	if release.IndexerID != "second" {
		t.Fatalf("download routed to %q, want second", release.IndexerID)
	}
}
