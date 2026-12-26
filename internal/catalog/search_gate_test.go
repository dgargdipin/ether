package catalog

import (
	"bufio"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// The search-quality gate: a corpus of real queries (testdata/searchgate/
// corpus.jsonl, derived from TMDB votes and popularity by
// scripts/derive_corpus.py) run through catalog.Search, the function every
// frontend reaches, against a Some-sized library (library.jsonl.gz, the
// 2026-11-08 Some walk) with TMDB's live search replaced by recorded
// answers (tmdb_search.jsonl.gz) and, when the tail exists, the long-tail
// index built from an export sample (export_sample.jsonl.gz: every export
// title the corpus's queries can reach) or, with ETHER_SEARCH_GATE_EXPORT
// set to a directory of TMDB daily exports, the whole export.
//
// It reports MRR, top-1 and top-5 per query class and fails when a class
// falls below the committed baseline (baseline.json) or a query that ranked
// its title first in the baseline no longer does (unless allowed in
// regressions.txt with a reason).
//
//	ETHER_SEARCH_GATE_EXPORT=<dir>   full export mode (movie_ids_*.json.gz, tv_series_ids_*.json.gz)
//	ETHER_SEARCH_GATE_WRITE=1        rewrite baseline.json from this run
//	ETHER_SEARCH_GATE_REPORT=<file>  write the per-query report (JSON)
//	ETHER_SEARCH_GATE_ONLY=<substr>  run only queries containing substr (debugging)
//	ETHER_SEARCH_GATE_LATENCY=1      also time warm searches (p50/p95) and count rows read
//	ETHER_SEARCH_GATE_SNAPSHOT=<file> use a prepared SQLite library for -race
//	ETHER_SEARCH_GATE_BAR=15,500     library = pop >= 15 or votes >= 500 (the Most preset), rest in the tail; report only

const searchGateDir = "testdata/searchgate"

// searchGateNow is the day the library, the recordings and the exports were taken.
var searchGateNow = time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)

type gateQuery struct {
	Class string `json:"class"`
	Query string `json:"query"`
	Types string `json:"types,omitempty"` // "", "m" or "tv"
	Top1  string `json:"top1"`
	// Alt are titles as good an answer as Top1 (the same match, votes
	// within 1.25x): either first counts as top-1.
	Alt  []string `json:"alt,omitempty"`
	Top5 []string `json:"top5,omitempty"`
	Why  string   `json:"why,omitempty"`
}

func (q gateQuery) id() string {
	if q.Types == "" {
		return q.Query
	}
	return q.Query + " [" + q.Types + "]"
}

// gateKey parses "m:603" or "tv:1396".
func gateKey(s string) (core.RatingKey, error) {
	kind, id, ok := strings.Cut(s, ":")
	n, err := strconv.ParseInt(id, 10, 64)
	if !ok || err != nil || n <= 0 {
		return 0, fmt.Errorf("bad key %q", s)
	}
	switch kind {
	case "m":
		return core.MovieKey(n), nil
	case "tv":
		return core.ShowKey(n), nil
	}
	return 0, fmt.Errorf("bad key %q", s)
}

func gateKeyString(k core.RatingKey) string {
	if k.Kind() == core.KindShow {
		return "tv:" + strconv.FormatInt(k.TMDB(), 10)
	}
	return "m:" + strconv.FormatInt(k.TMDB(), 10)
}

// gateLibTitle is one library row as committed (short names keep the file small).
type gateLibTitle struct {
	K      string  `json:"k"`
	T      string  `json:"t"`
	O      string  `json:"o,omitempty"`
	D      string  `json:"d,omitempty"`
	V      int     `json:"v,omitempty"`
	R      float64 `json:"r,omitempty"`
	P      float64 `json:"p,omitempty"`
	L      string  `json:"l,omitempty"`
	Poster string  `json:"pp,omitempty"`
}

func (g gateLibTitle) title() (core.Title, error) {
	key, err := gateKey(g.K)
	if err != nil {
		return core.Title{}, err
	}
	typ := core.TypeMovie
	if key.Kind() == core.KindShow {
		typ = core.TypeShow
	}
	t := core.Title{Key: key, Type: typ, IDs: core.IDs{TMDB: key.TMDB()}, Title: g.T, OriginalTitle: g.O,
		SortTitle: sortTitle(g.T), Language: g.L, Rating: g.R, VoteCount: g.V, Popularity: g.P, PosterPath: g.Poster}
	if g.O == "" {
		t.OriginalTitle = g.T
	}
	if d := tmdb.ParseDate(g.D); !d.IsZero() {
		t.Released, t.Year = d, d.Year()
	}
	return t, nil
}

func gateOpen(t testing.TB, name string) io.ReadCloser {
	t.Helper()
	f, err := os.Open(filepath.Join(searchGateDir, name))
	if err != nil {
		t.Fatalf("search gate: %v", err)
	}
	if !strings.HasSuffix(name, ".gz") {
		return f
	}
	zr, err := gzip.NewReader(f)
	if err != nil {
		f.Close()
		t.Fatalf("search gate: %s: %v", name, err)
	}
	return struct {
		io.Reader
		io.Closer
	}{zr, f}
}

func gateLines(t testing.TB, name string, each func([]byte) error) {
	t.Helper()
	r := gateOpen(t, name)
	defer r.Close()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for line := 1; sc.Scan(); line++ {
		if len(strings.TrimSpace(sc.Text())) == 0 {
			continue
		}
		if err := each(sc.Bytes()); err != nil {
			t.Fatalf("search gate: %s:%d: %v", name, line, err)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("search gate: %s: %v", name, err)
	}
}

func loadGateCorpus(t testing.TB) []gateQuery {
	var out []gateQuery
	gateLines(t, "corpus.jsonl", func(b []byte) error {
		var q gateQuery
		if err := json.Unmarshal(b, &q); err != nil {
			return err
		}
		if _, err := gateKey(q.Top1); err != nil {
			return err
		}
		out = append(out, q)
		return nil
	})
	return out
}

func loadGateLibrary(t testing.TB) []core.Title {
	var out []core.Title
	gateLines(t, "library.jsonl.gz", func(b []byte) error {
		var g gateLibTitle
		if err := json.Unmarshal(b, &g); err != nil {
			return err
		}
		ti, err := g.title()
		if err != nil {
			return err
		}
		out = append(out, ti)
		return nil
	})
	return out
}

// gateTMDB answers searches from recordings and fails everything else, as
// an unreachable provider would.
type gateTMDB struct {
	pages map[string]gateRecorded // path|query|page, immutable after loading
}

type gateRecorded struct {
	TotalPages int               `json:"total_pages"`
	Results    []json.RawMessage `json:"results"`
}

var errGateOffline = errors.New("search gate: offline")

func loadGateTMDB(t testing.TB) *gateTMDB {
	g := &gateTMDB{pages: map[string]gateRecorded{}}
	gateLines(t, "tmdb_search.jsonl.gz", func(b []byte) error {
		var r struct {
			Path  string `json:"path"`
			Query string `json:"query"`
			Page  int    `json:"page"`
			gateRecorded
		}
		if err := json.Unmarshal(b, &r); err != nil {
			return err
		}
		g.pages[r.Path+"|"+r.Query+"|"+strconv.Itoa(r.Page)] = r.gateRecorded
		return nil
	})
	return g
}

func gateSearch[T any](g *gateTMDB, path, q string, page int) (*tmdb.Paged[T], error) {
	rec, ok := g.pages[path+"|"+q+"|"+strconv.Itoa(page)]
	out := &tmdb.Paged[T]{Page: page, TotalPages: rec.TotalPages}
	if !ok {
		return out, nil
	}
	for _, raw := range rec.Results {
		var v T
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, err
		}
		out.Results = append(out.Results, v)
	}
	out.TotalResults = len(out.Results)
	return out, nil
}

func (g *gateTMDB) SearchMulti(_ context.Context, q string, page int) (*tmdb.Paged[tmdb.MultiResult], error) {
	return gateSearch[tmdb.MultiResult](g, "/search/multi", q, page)
}

func (g *gateTMDB) SearchMovies(_ context.Context, q string, page int) (*tmdb.Paged[tmdb.Movie], error) {
	return gateSearch[tmdb.Movie](g, "/search/movie", q, page)
}

func (g *gateTMDB) SearchTV(_ context.Context, q string, page int) (*tmdb.Paged[tmdb.TVShow], error) {
	return gateSearch[tmdb.TVShow](g, "/search/tv", q, page)
}

func (*gateTMDB) MovieDetails(context.Context, int64) (*tmdb.MovieDetails, error) {
	return nil, errGateOffline
}
func (*gateTMDB) TVDetails(context.Context, int64) (*tmdb.TVDetails, error) {
	return nil, errGateOffline
}
func (*gateTMDB) SeasonDetails(context.Context, int64, int) (*tmdb.SeasonDetails, error) {
	return nil, errGateOffline
}
func (*gateTMDB) EpisodeExternalIDs(context.Context, int64, int, int) (*tmdb.ExternalIDs, error) {
	return nil, errGateOffline
}
func (*gateTMDB) CollectionDetails(context.Context, int64) (*tmdb.CollectionDetails, error) {
	return nil, errGateOffline
}
func (*gateTMDB) DiscoverMovies(context.Context, tmdb.DiscoverParams) (*tmdb.Paged[tmdb.Movie], error) {
	return nil, errGateOffline
}
func (*gateTMDB) DiscoverTV(context.Context, tmdb.DiscoverParams) (*tmdb.Paged[tmdb.TVShow], error) {
	return nil, errGateOffline
}
func (*gateTMDB) TrendingMovies(context.Context, string, int) (*tmdb.Paged[tmdb.Movie], error) {
	return nil, errGateOffline
}
func (*gateTMDB) TrendingTV(context.Context, string, int) (*tmdb.Paged[tmdb.TVShow], error) {
	return nil, errGateOffline
}
func (*gateTMDB) TrendingAll(context.Context, string, int) (*tmdb.Paged[tmdb.MultiResult], error) {
	return nil, errGateOffline
}
func (*gateTMDB) MovieList(context.Context, string, int) (*tmdb.Paged[tmdb.Movie], error) {
	return nil, errGateOffline
}
func (*gateTMDB) TVList(context.Context, string, int) (*tmdb.Paged[tmdb.TVShow], error) {
	return nil, errGateOffline
}
func (*gateTMDB) MovieSimilar(context.Context, int64, int) (*tmdb.Paged[tmdb.Movie], error) {
	return nil, errGateOffline
}
func (*gateTMDB) MovieRecommendations(context.Context, int64, int) (*tmdb.Paged[tmdb.Movie], error) {
	return nil, errGateOffline
}
func (*gateTMDB) TVSimilar(context.Context, int64, int) (*tmdb.Paged[tmdb.TVShow], error) {
	return nil, errGateOffline
}
func (*gateTMDB) TVRecommendations(context.Context, int64, int) (*tmdb.Paged[tmdb.TVShow], error) {
	return nil, errGateOffline
}
func (*gateTMDB) FindByExternalID(context.Context, string, string) (*tmdb.FindResult, error) {
	return nil, errGateOffline
}
func (*gateTMDB) Genres(context.Context, string) ([]tmdb.Genre, error) { return nil, errGateOffline }

// The gate builds its database and immutable search indexes lazily. The
// package owns them so even repeated runs (-count) only build them once.
var gateFixture struct {
	once    sync.Once
	db      *sql.DB
	fake    *gateTMDB
	library map[core.RatingKey]core.Title
	index   *titleIndex
	tail    *tailIndex
	tempDir string
}

func TestMain(m *testing.M) {
	m.Run()
	if gateFixture.db != nil {
		_ = gateFixture.db.Close()
	}
	if gateFixture.tempDir != "" {
		_ = os.RemoveAll(gateFixture.tempDir)
	}
}

type searchGate struct {
	c       *Catalog
	library map[core.RatingKey]core.Title
	tail    int // tail titles indexed (0 when disabled or unavailable)

	idleTime, resetTime time.Duration
}

func newSearchGate(t testing.TB) *searchGate {
	t.Helper()
	gateFixture.once.Do(func() { buildSearchGateFixture(t) })
	if gateFixture.index == nil {
		t.Fatal("search gate: fixture setup failed")
	}
	c, err := New(gateFixture.db, gateFixture.fake, config.Catalog{}, nil, WithNow(func() time.Time { return searchGateNow }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	c.searchIx.ix.Store(gateFixture.index)
	c.searchIx.gen, c.searchIx.at = c.writeGen.Load(), searchGateNow
	g := &searchGate{c: c, library: gateFixture.library}
	if tail := gateFixture.tail; tail != nil {
		// The package fixture already built the short heads. Each catalogue
		// takes its own handle to the shared, immutable in-memory index.
		c.setTailIndex(tail)
		g.tail = tail.len()
	}
	return g
}

func buildSearchGateFixture(t testing.TB) {
	t.Helper()
	ctx := context.Background()
	start := time.Now()
	bar := os.Getenv("ETHER_SEARCH_GATE_BAR")
	snapshot := os.Getenv("ETHER_SEARCH_GATE_SNAPSHOT")
	useSnapshot := raceEnabled && snapshot != "" && bar == "" && os.Getenv(store.TestPostgresEnv) == ""
	var db *sql.DB
	if useSnapshot {
		db = openGateSnapshot(t, snapshot)
		t.Logf("search gate: copied and opened prepared library database in %s", time.Since(start))
	} else {
		var err error
		db, err = store.OpenMemory(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("search gate: opened empty fixture database in %s", time.Since(start))
	}
	gateFixture.db = db

	start = time.Now()
	fake := loadGateTMDB(t)
	lib := loadGateLibrary(t)
	if bar != "" {
		// A smaller library (for example "15,500", the Most preset): the
		// rest of the Some library moves to the tail. Not baseline-checked.
		pop, votes, _ := strings.Cut(bar, ",")
		p, _ := strconv.ParseFloat(pop, 64)
		v, _ := strconv.Atoi(votes)
		lib = slices.DeleteFunc(lib, func(ti core.Title) bool { return ti.Popularity < p && ti.VoteCount < v })
	}
	library := make(map[core.RatingKey]core.Title, len(lib))
	for _, ti := range lib {
		library[ti.Key] = ti
	}
	t.Logf("search gate: loaded recordings and library rows in %s", time.Since(start))

	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return searchGateNow }))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !useSnapshot {
		start = time.Now()
		seedGateLibrary(t, c, lib)
		t.Logf("search gate: seeded %d library rows in %s", len(lib), time.Since(start))
	}

	start = time.Now()
	ix, err := c.loadTitleIndex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("search gate: built library index in %s", time.Since(start))

	start = time.Now()
	tail := loadGateTail(t, library, fake)
	if tail != nil {
		tail.ix.buildShortHeads()
		t.Logf("search gate: built %d-title tail index in %s", tail.len(), time.Since(start))
	}
	gateFixture.fake = fake
	gateFixture.library = library
	gateFixture.tail = tail
	gateFixture.index = ix
}

func seedGateLibrary(t testing.TB, c *Catalog, lib []core.Title) {
	t.Helper()
	for chunk := range store.Chunks(lib, 1000) {
		if err := c.upsertMany(context.Background(), chunk, upsertOpts{browsable: true}); err != nil {
			t.Fatal(err)
		}
	}
}

// Reset only the transient summaries and title writes from this query. The
// immutable library and tail indexes and the per-query remote result cache
// are reused. Drain detached work before inspecting what the query changed.
func (g *searchGate) reset(t testing.TB) {
	t.Helper()
	c := g.c
	start := time.Now()
	if idle := c.BackgroundIdle(); idle != nil {
		<-idle
	}
	g.idleTime += time.Since(start)
	start = time.Now()
	c.listSummaryMu.Lock()
	if len(c.listSummaries) > 0 {
		c.listSummaries = nil
	}
	c.listSummaryMu.Unlock()

	c.searchIx.freshMu.Lock()
	changed := c.searchIx.latest
	if len(changed) == 0 {
		c.searchIx.freshMu.Unlock()
		g.resetTime += time.Since(start)
		return
	}
	c.searchIx.fresh = nil
	c.searchIx.latest = nil
	c.searchIx.freshMu.Unlock()

	// Recent-write keys come from publication after a commit. Reads and the
	// recorded search responses do not add keys to this overlay.
	ctx := context.Background()
	var extra []any
	for rawKey := range changed {
		if lt, ok := g.library[core.RatingKey(rawKey)]; ok {
			if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET popularity=?, vote_count=?, rating=?
				WHERE key=? AND (popularity<>? OR vote_count<>? OR rating<>?)`,
				lt.Popularity, lt.VoteCount, lt.Rating, rawKey, lt.Popularity, lt.VoteCount, lt.Rating); err != nil {
				t.Fatal(err)
			}
			continue
		}
		extra = append(extra, rawKey)
	}
	for chunk := range store.Chunks(extra, 200) {
		if _, err := c.db.ExecContext(ctx, `DELETE FROM catalog_titles WHERE key IN (`+placeholders(len(chunk))+`)`, chunk...); err != nil {
			t.Fatal(err)
		}
	}
	c.cacheMu.Lock()
	for key := range changed {
		delete(c.titleCache, core.RatingKey(key))
	}
	c.cacheMu.Unlock()
	g.resetTime += time.Since(start)
}

func (q gateQuery) types() []core.MediaType {
	switch q.Types {
	case "m":
		return []core.MediaType{core.TypeMovie}
	case "tv":
		return []core.MediaType{core.TypeShow}
	}
	return nil
}

// gateResult is one query's outcome.
type gateResult struct {
	ID    string   `json:"id"`
	Class string   `json:"class"`
	Rank  int      `json:"rank"`    // of top1, 1-based; 0 when not in the first gateLimit
	Top5  bool     `json:"top5"`    // every top5 title in the first five
	Got   []string `json:"got"`     // the first five, "key title (year) score"
	Want  string   `json:"want"`    // top1
	Out   int      `json:"outside"` // results from outside the library in the first five
	Rows  int64    `json:"rows"`    // rows read by the search
	Stmts int64    `json:"stmts"`   // statements run by the search
}

const gateLimit = 20

func (g *searchGate) run(t testing.TB, q gateQuery) gateResult {
	t.Helper()
	ctx, qs := store.WithQueryStats(context.Background())
	items, err := g.c.Search(ctx, q.Query, q.types(), gateLimit)
	if err != nil {
		t.Fatalf("search %q: %v", q.Query, err)
	}
	want := map[core.RatingKey]bool{}
	for _, s := range append([]string{q.Top1}, q.Alt...) {
		k, err := gateKey(s)
		if err != nil {
			t.Fatal(err)
		}
		want[k] = true
	}
	r := gateResult{ID: q.id(), Class: q.Class, Want: q.Top1, Rows: qs.Rows(), Stmts: qs.Queries()}
	for i, it := range items {
		if want[it.Key] && r.Rank == 0 {
			r.Rank = i + 1
		}
		if i < 5 {
			r.Got = append(r.Got, fmt.Sprintf("%s %s (%d) %.3f", gateKeyString(it.Key), it.Title, it.Year, it.SearchScore))
			if _, lib := g.library[it.Key]; !lib {
				r.Out++
			}
		}
	}
	r.Top5 = r.Rank >= 1 && r.Rank <= 5
	for _, s := range q.Top5 {
		k, err := gateKey(s)
		if err != nil {
			t.Fatal(err)
		}
		in := false
		for i := 0; i < min(5, len(items)); i++ {
			in = in || items[i].Key == k
		}
		r.Top5 = r.Top5 && in
	}
	g.reset(t)
	return r
}

// gateClass is one class's summary.
type gateClass struct {
	N    int     `json:"n"`
	MRR  float64 `json:"mrr"`
	Top1 float64 `json:"top1"`
	Top5 float64 `json:"top5"`
}

type gateBaseline struct {
	Note    string               `json:"note"`
	Classes map[string]gateClass `json:"classes"`
	Ranks   map[string]int       `json:"ranks"` // query id -> rank of its top1
}

func summarize(results []gateResult) map[string]gateClass {
	acc := map[string]*gateClass{}
	for _, r := range results {
		for _, cl := range []string{r.Class, "all"} {
			a := acc[cl]
			if a == nil {
				a = &gateClass{}
				acc[cl] = a
			}
			a.N++
			if r.Rank > 0 {
				a.MRR += 1 / float64(r.Rank)
			}
			if r.Rank == 1 {
				a.Top1++
			}
			if r.Top5 {
				a.Top5++
			}
		}
	}
	out := map[string]gateClass{}
	for cl, a := range acc {
		n := float64(a.N)
		out[cl] = gateClass{N: a.N, MRR: round4(a.MRR / n), Top1: round4(a.Top1 / n), Top5: round4(a.Top5 / n)}
	}
	return out
}

func round4(f float64) float64 { return math.Round(f*1e4) / 1e4 }

func loadGateRegressions(t testing.TB) map[string]string {
	out := map[string]string{}
	f, err := os.Open(filepath.Join(searchGateDir, "regressions.txt"))
	if errors.Is(err, os.ErrNotExist) {
		return out
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		id, why, _ := strings.Cut(line, "\t")
		out[id] = why
	}
	return out
}

// The race shard uses the same library, tail and TMDB recordings as the full
// gate. Keep cases for each query class and media filter, including cases
// that drive different paths within a class (such as a year fallback versus
// a literal title ending in a year).
func searchGateRaceCorpus(t *testing.T, corpus []gateQuery) []gateQuery {
	t.Helper()
	groups := []struct {
		class string
		ids   []string
	}{
		// Short literals, standalone numbers and crowded keyword results.
		{"common", []string{"it", "x", "9", "1917", "home", "office", "money heist"}},
		// Exact titles, article stripping, punctuation and release filtering.
		{"famous", []string{"the godfather", "godfather", "breaking bad", "spider-man", "spiderman", "project hail mary"}},
		// Accent folding, alternate names, unspaced scripts and a repeated
		// query ("money heist") that can use the remote result cache.
		{"foreign", []string{"amelie", "amélie", "le fabuleux destin d'amélie poulain", "千と千尋の神隠し", "霸王别姬", "기생충", "москва слезам не верит", "money heist"}},
		{"kids", []string{"bluey", "finding nemo", "nemo"}},
		// Token prefixes and non-leading matches.
		{"partial", []string{"blade run", "the shawsh", "game of", "return of the king", "endgame", "no way home"}},
		{"people", []string{"elvis", "napoleon", "ray"}},
		// Same-name remakes and alternate acceptable winners.
		{"remake", []string{"the lion king [m]", "suspiria"}},
		{"sequel", []string{"alien 1979", "dune 1984", "blade runner 2049", "toy story 3", "frozen 2", "frozen ii"}},
		// Mixed media, movie-only and show-only searches.
		{"showmovie", []string{"fargo", "fargo [m]", "fargo [tv]", "hannibal [m]", "hannibal [tv]"}},
		// Tail-only titles and tail results with competing TMDB summaries.
		{"tail", []string{"...and then it happened", "beat mx", "chom và sa", "gangster project", "lady dynamite"}},
		// Transpositions, deletions and substitutions, with both empty and
		// populated TMDB responses.
		{"typo", []string{"godfahter", "interstellr", "forrest gum", "the dark night", "the guilded age"}},
	}
	var sample []gateQuery
	for _, group := range groups {
		for _, id := range group.ids {
			i := slices.IndexFunc(corpus, func(q gateQuery) bool {
				return q.Class == group.class && q.id() == id
			})
			if i == -1 {
				t.Fatalf("search gate: race query %q missing from class %q", id, group.class)
			}
			sample = append(sample, corpus[i])
		}
	}
	return sample
}

func TestSearchQualityGate(t *testing.T) {
	if testing.Short() {
		t.Skip("search quality gate builds a 38k-title library")
	}
	corpus := loadGateCorpus(t)
	// Windows and macOS CI run the full quality gate without -race. Keep
	// explicit gate modes on the full selection path so reports and baseline
	// writes use the same input whether or not the detector is enabled.
	raceSample := raceEnabled && os.Getenv("ETHER_SEARCH_GATE_ONLY") == "" &&
		os.Getenv("ETHER_SEARCH_GATE_EXPORT") == "" && os.Getenv("ETHER_SEARCH_GATE_NOTAIL") == "" &&
		os.Getenv("ETHER_SEARCH_GATE_REPORT") == "" && os.Getenv("ETHER_SEARCH_GATE_WRITE") == "" &&
		os.Getenv("ETHER_SEARCH_GATE_LATENCY") == "" && os.Getenv("ETHER_SEARCH_GATE_BAR") == ""
	if raceSample {
		corpus = searchGateRaceCorpus(t, corpus)
		t.Logf("search gate: running %d representative queries under the race detector", len(corpus))
	}
	g := newSearchGate(t)
	only := os.Getenv("ETHER_SEARCH_GATE_ONLY")
	started := time.Now()
	var results []gateResult
	for _, q := range corpus {
		if only != "" && !strings.Contains(q.id(), only) {
			continue
		}
		results = append(results, g.run(t, q))
	}
	t.Logf("search gate: queries took %s including %s waiting for background work and %s resetting", time.Since(started), g.idleTime, g.resetTime)
	classes := summarize(results)
	names := make([]string, 0, len(classes))
	for cl := range classes {
		names = append(names, cl)
	}
	sort.Strings(names)
	mode := "library + recorded TMDB (no tail)"
	if g.tail > 0 {
		mode = fmt.Sprintf("library + recorded TMDB + tail of %d titles", g.tail)
	}
	t.Logf("search gate: %d queries, library %d titles, %s", len(results), len(g.library), mode)
	t.Logf("%-10s %4s %7s %7s %7s", "class", "n", "MRR", "top1", "top5")
	for _, cl := range names {
		s := classes[cl]
		t.Logf("%-10s %4d %7.4f %7.4f %7.4f", cl, s.N, s.MRR, s.Top1, s.Top5)
	}
	for _, r := range results {
		if r.Rank != 1 || !r.Top5 {
			t.Logf("miss %-10s %-34q rank %2d top5 %-5v want %s got %s", r.Class, r.ID, r.Rank, r.Top5, r.Want, strings.Join(r.Got, " | "))
		}
	}
	if path := os.Getenv("ETHER_SEARCH_GATE_REPORT"); path != "" {
		b, _ := json.MarshalIndent(map[string]any{"mode": mode, "classes": classes, "results": results}, "", " ")
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if raceSample || only != "" || os.Getenv("ETHER_SEARCH_GATE_BAR") != "" {
		return
	}
	ranks := map[string]int{}
	for _, r := range results {
		ranks[r.ID] = r.Rank
	}
	basePath := filepath.Join(searchGateDir, "baseline.json")
	if os.Getenv("ETHER_SEARCH_GATE_WRITE") != "" {
		b, _ := json.MarshalIndent(gateBaseline{Note: mode, Classes: classes, Ranks: ranks}, "", " ")
		if err := os.WriteFile(basePath, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s", basePath)
		return
	}
	raw, err := os.ReadFile(basePath)
	if err != nil {
		t.Fatalf("search gate: no baseline: %v", err)
	}
	var base gateBaseline
	if err := json.Unmarshal(raw, &base); err != nil {
		t.Fatal(err)
	}
	for _, cl := range names {
		b, ok := base.Classes[cl]
		s := classes[cl]
		if !ok {
			continue
		}
		if s.MRR+1e-9 < b.MRR || s.Top1+1e-9 < b.Top1 || s.Top5+1e-9 < b.Top5 {
			t.Errorf("class %s fell below the baseline: MRR %.4f (was %.4f), top1 %.4f (was %.4f), top5 %.4f (was %.4f)", cl, s.MRR, b.MRR, s.Top1, b.Top1, s.Top5, b.Top5)
		}
	}
	allowed := loadGateRegressions(t)
	for _, r := range results {
		if base.Ranks[r.ID] == 1 && r.Rank != 1 {
			if why, ok := allowed[r.ID]; ok {
				t.Logf("allowed regression %q: %s", r.ID, why)
				continue
			}
			t.Errorf("regression: %q ranked %s first in the baseline, now at %d: %s", r.ID, r.Want, r.Rank, strings.Join(r.Got, " | "))
		}
	}
	if os.Getenv("ETHER_SEARCH_GATE_LATENCY") != "" {
		g.latency(t, corpus)
	}
}

// latency times warm searches (each query run once to warm, then timed)
// and reports rows read; wall time on a loaded machine is a rough guide,
// rows and statements are the work metric.
func (g *searchGate) latency(t *testing.T, corpus []gateQuery) {
	var durs []time.Duration
	var rows, stmts []int64
	for round := 0; round < 2; round++ {
		for _, q := range corpus {
			ctx, qs := store.WithQueryStats(context.Background())
			start := time.Now()
			if _, err := g.c.Search(ctx, q.Query, q.types(), gateLimit); err != nil {
				t.Fatal(err)
			}
			d := time.Since(start)
			if round == 1 {
				durs = append(durs, d)
				rows = append(rows, qs.Rows())
				stmts = append(stmts, qs.Queries())
			}
			g.reset(t)
		}
	}
	slices.Sort(durs)
	slices.Sort(rows)
	slices.Sort(stmts)
	pct := func(n int, p float64) int { return min(n-1, int(math.Ceil(p*float64(n)))-1) }
	t.Logf("warm catalog.Search over %d queries: p50 %v p95 %v max %v; rows read p50 %d p95 %d max %d; statements p50 %d max %d",
		len(durs), durs[pct(len(durs), .5)], durs[pct(len(durs), .95)], durs[len(durs)-1],
		rows[pct(len(rows), .5)], rows[pct(len(rows), .95)], rows[len(rows)-1], stmts[pct(len(stmts), .5)], stmts[len(stmts)-1])
}
