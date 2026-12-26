package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/cardigann"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/stremio"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// Keep the production search stack. Replace external transports, the
// installed source backend and the hosted ranking plugin with fixtures.
type searchBarrier struct {
	site     string
	gate     chan struct{}
	mu       sync.Mutex
	reached  bool
	real     bool
	requests map[string]bool
}

func (b *searchBarrier) ask(ctx context.Context, site string) error {
	b.mu.Lock()
	if !core.KeepWork(ctx) {
		if site == b.site || (site != "caps" && site != "manifest") {
			b.requests[site] = true
		}
		b.mu.Unlock()
		return nil
	}
	block := site == b.site
	b.reached = b.reached || block
	b.mu.Unlock()
	if block {
		<-b.gate
		return core.ErrSourceUnavailable
	}
	return nil
}

func (b *searchBarrier) dependency(ctx context.Context, site string) error {
	if core.KeepWork(ctx) && site == b.site {
		b.real = true
	}
	return b.ask(ctx, site)
}

// Both SQL drivers look up the statement recorder inside QueryContext.
// Pause there, while any work shared by SeriesNamesake is still in flight.
type namesakeQuery struct {
	context.Context
	stats *store.QueryStats
	enter func()
}

func (c *namesakeQuery) Value(key any) any {
	v := c.Context.Value(key)
	if v == c.stats {
		c.enter()
	}
	return v
}

type barrierBackend struct {
	t       *testing.T
	barrier *searchBarrier
	label   string
}

func (b barrierBackend) FetchNZB(ctx context.Context, r core.Release, reserve func(context.Context, string) error) ([]byte, error) {
	if core.KeepWork(ctx) {
		b.t.Error("unexpected Keep grab")
		return nil, core.ErrSourceUnavailable
	}
	if err := reserve(ctx, "grab"); err != nil {
		return nil, err
	}
	_ = b.barrier.ask(ctx, "playback payload")
	return fmt.Appendf(nil, `<nzb><file subject="%s.mkv" poster="test"><groups><group>test</group></groups><segments><segment bytes="512" number="1">test@example.invalid</segment></segments></file></nzb>`, r.Name), nil
}
func (b barrierBackend) ResolveTorrent(context.Context, core.Release, func(context.Context, string) error) (core.Release, error) {
	b.t.Error("unexpected torrent grab")
	return core.Release{}, core.ErrSourceUnavailable
}

func (b barrierBackend) SearchDependsOnPurpose(context.Context) bool { return b.label == "hosted" }
func (b barrierBackend) Search(ctx context.Context, req core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
	if err := reserve(ctx, "hit"); err != nil {
		return nil, err
	}
	if err := b.barrier.ask(ctx, b.label); err != nil {
		return nil, err
	}
	name := "The.Signal.1999"
	if req.Type == core.TypeEpisode {
		name = fmt.Sprintf("Boundary.Bay.S%02dE03", req.Season)
		if b.barrier.site == "year" {
			name = "Boundary.Bay.1995.S01E03"
		}
	}
	r := core.Release{ID: "match", GUID: "match", Name: name + ".1080p.WEB-DL.H264-GRP", Size: 2 << 30, Protocol: core.ProtocolTorrent, InfoHash: "1234567890123456789012345678901234567890"}
	if !core.KeepWork(ctx) {
		r.Protocol = core.ProtocolUsenet
		r.InfoHash = ""
	}
	if b.barrier.site == "ids" {
		r.TitleIDs.TVDB = 99999
	}
	return []core.Release{r}, nil
}

// The plugin logs while holding the actual hot instance. A shared
// one-instance pool would leave the foreground score waiting.
type barrierPlugin struct {
	plugins.Host
	rt plugins.HotRuntime
	b  *searchBarrier
}

func (p *barrierPlugin) Log(ctx context.Context, _ string, _ string, _ map[string]any) error {
	return p.b.dependency(ctx, "ranking")
}
func (p *barrierPlugin) HotReady(string) (plugins.HotRuntime, bool) { return p.rt, true }
func (p *barrierPlugin) RecordRanking(ctx context.Context, _ string, _ plugins.RankingReport) {
	if core.KeepWork(ctx) {
		panic("Keep changed plugin health")
	}
}

func (b *searchBarrier) ranking(t *testing.T) adapters.Ranking {
	t.Helper()
	p := &barrierPlugin{b: b}
	reg := extend.New()
	m := plugins.Manifest{ID: "test.rank", Version: "1.0.0", Ether: &plugins.EtherBlock{
		Runtime:     plugins.RuntimeDecl{Kind: "hosted", Entry: "rank.js"},
		Contributes: plugins.Contributes{RankingSteps: []plugins.RankingStepMeta{{Key: "step", Label: "Step"}}},
	}}
	if err := reg.Register(plugins.DescriptorsFor(m)...); err != nil {
		t.Fatal(err)
	}
	eng := wasm.NewEngine(quietLog())
	t.Cleanup(func() { _ = eng.Close() })
	rt, err := plugins.HostedRuntimeFactory(eng)(plugins.Installed{ID: m.ID, Manifest: m, Host: p, RuntimeLimits: &plugins.RuntimeLimits{PoolSize: 1}, Files: func(string) ([]byte, bool) {
		return []byte(`globalThis.rank_key = c => { ether.log("rank"); if (!c.clientCaps.maxHeight) throw Error("offline"); return 10; };`), true
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	p.rt = rt.(plugins.HotRuntime)
	return adapters.Ranking{Manager: p, Registry: reg}
}

func (b *searchBarrier) stack(t *testing.T, db *sql.DB) (*resolver.Service, *core.Title, func()) {
	t.Helper()
	cfg := config.Defaults(t.TempDir())
	cfg.Quality.Default, cfg.Quality.DefaultAway = "1080p", "1080p"
	title := &core.Title{Type: core.TypeMovie, Key: core.MovieKey(603), Title: "The Signal", Year: 1999, Runtime: 120 * time.Minute, IDs: core.IDs{TMDB: 603, IMDB: "tt0133093"}}
	ix := config.Indexer{ID: "test", Name: "Source", Enabled: true, Kind: "addon", Plugin: "test.source", URL: "https://index.invalid", Protocol: "torrent", APIKey: "test"}
	switch b.site {
	case "episode", "special", "year", "namesake", "ids", "cour":
		season := 1
		if b.site == "special" {
			season = 0
		}
		title = &core.Title{Type: core.TypeEpisode, Key: core.EpisodeKey(1396, season, 3), ShowKey: core.ShowKey(1396), ShowTitle: "Boundary Bay", Season: season, Episode: 3, ShowYear: 2005, ShowIDs: core.IDs{TMDB: 1396, TVDB: 81189}, Runtime: 49 * time.Minute}
		if b.site == "cour" {
			title.Keywords = []string{"anime"}
			title.Language = "ja"
			title.Genres = []string{"Animation"}
		}
	case "ranking":
		for i := range cfg.Quality.Profiles {
			cfg.Quality.Profiles[i].PluginScores = map[string]json.RawMessage{"plugin:test.rank/step": json.RawMessage("{}")}
		}
	case "torznab", "prowlarr", "caps":
		ix.Kind = "newznab"
	case "cardigann":
		ix.Kind = "cardigann"
		ix.Definition = "fakerss"
		ix.Settings = map[string]string{"sort": "added"}
	case "manifest", "stremio":
		ix.Kind = "stremio"
	case "zilean":
		ix.Kind = "zilean"
	}
	transport := keepTransport(func(r *http.Request) (*http.Response, error) {
		label, body := b.site, "<rss><channel/></rss>"
		switch {
		case r.URL.Query().Get("t") == "caps":
			label = "caps"
			body = `<caps><searching><search available="yes" supportedParams="q"/></searching></caps>`
		case ix.IsBuiltin():
			body = "<rss><channel/></rss>"
		case strings.HasSuffix(r.URL.Path, "manifest.json"):
			label = "manifest"
			body = `{"id":"example","name":"Example","version":"1.0.0","types":["movie"],"resources":["stream"],"catalogs":[]}`
		case ix.IsStremio():
			label = "stremio"
			body = `{"streams":[]}`
		}
		if err := b.ask(r.Context(), label); err != nil {
			return nil, err
		}
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	opts := newznab.Options{UnguardedTransportForTests: transport}
	client := &http.Client{Transport: transport}
	if b.site == "prowlarr" {
		opts.ProwlarrURL = ix.URL
	}
	label := "plugin"
	if slices.Contains([]string{"film", "episode", "special", "hosted"}, b.site) {
		label = b.site
	}
	opts.Backend = func(ix config.Indexer) (newznab.Backend, error) {
		return barrierBackend{t: t, barrier: b, label: label}, nil
	}
	if ix.IsStremio() {
		opts.Backend = stremio.NewService(client).Backend
	}
	if ix.IsBuiltin() {
		sites := cardigann.New(cardigann.Options{HTTPClient: client})
		data, err := os.ReadFile("../cardigann/testdata/rss.yml")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = sites.Install(t.Context(), []byte(strings.ReplaceAll(string(data), "TV/HD", "Movies/HD")), "", ""); err != nil {
			t.Fatal(err)
		}
		opts.Backend = sites.Backend
	}
	fleet := newznab.NewManager(nil, []config.Indexer{ix}, opts)
	d := debrid.NewService(cfg.Debrid, debrid.Options{})
	streams := adapters.NewStreamSources(fleet)
	sources := debrid.NewIndexer(&livetv.VODIndexer{Inner: streams, Service: func() *livetv.Service { return nil }}, d)
	ro := resolver.Options{SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }, SpecialTitles: func(context.Context, int64) []string { return []string{"Extra"} }}
	a := &App{db: db}
	switch b.site {
	case "cour":
		rt := keepTransport(func(r *http.Request) (*http.Response, error) {
			if err := b.dependency(r.Context(), "cour"); err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`[{"type":"TV","anilist_id":1,"themoviedb_id":{"tv":1396},"season":{"tmdb":1}}]`))}, nil
		})
		ro.AnimeCour = stremio.NewServiceWithOptions(stremio.Options{Anime: animemap.New(animemap.Options{URL: "https://map.invalid/primary", Client: &http.Client{Transport: rt}})})
	case "year", "ids", "namesake":
		rt := keepTransport(func(r *http.Request) (*http.Response, error) {
			body := `{"page":1,"total_pages":1,"results":[]}`
			if b.site == "ids" {
				body = `{"id":1396,"external_ids":{"tvdb_id":99999}}`
			}
			if err := b.dependency(r.Context(), b.site); err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		a.tmdb = tmdb.New("fixture", quietLog(), tmdb.WithTestTransport(rt), tmdb.WithMaxRetries(0))
		t.Cleanup(a.tmdb.Close)
		if b.site == "ids" {
			ro.VerifyTitleIDs = a.verifyTitleIDs
			break
		}
		cat, err := catalog.New(db, a.tmdb, cfg.Catalog, quietLog())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cat.Close)
		a.catalog = cat
		ro.SeriesYearConflict = a.seriesYearConflict
		ro.SeriesNamesake = func(ctx context.Context, key core.RatingKey, title string, year int) (bool, error) {
			if b.site != "namesake" {
				return a.seriesNamesake(ctx, key, title, year)
			}
			recorded, stats := store.WithQueryStats(ctx)
			var blocked error
			query := &namesakeQuery{recorded, stats, sync.OnceFunc(func() { blocked = b.dependency(ctx, "namesake") })}
			found, err := a.seriesNamesake(query, key, title, year)
			return found, errors.Join(err, blocked)
		}
	}
	svc := resolver.New(sources, nil, nil, cfg, ro)
	if b.site == "ranking" {
		svc.SetRankingHooks(b.ranking(t))
	}
	return svc, title, func() { svc.Close(); d.Close(); fleet.Close() }
}

func TestKeepSearchBarriers(t *testing.T) {
	// Play alone on beta, with these same transports and release facts.
	const film = "The.Signal.1999.1080p.WEB-DL.H264-GRP"
	const episode = "Boundary.Bay.S01E03.1080p.WEB-DL.H264-GRP"
	for _, tc := range []struct{ site, want string }{
		{"film", film}, {"episode", episode}, {"special", "Boundary.Bay.S00E03.1080p.WEB-DL.H264-GRP"},
		{"cour", episode}, {"namesake", episode}, {"year", "Boundary.Bay.1995.S01E03.1080p.WEB-DL.H264-GRP"},
		{"ids", episode}, {"ranking", film}, {"caps", ""}, {"torznab", ""}, {"prowlarr", ""}, {"zilean", ""},
		{"cardigann", ""}, {"manifest", ""}, {"stremio", ""}, {"hosted", film}, {"plugin", film},
	} {
		site := tc.site
		t.Run(site, func(t *testing.T) {
			var baseline, laterBaseline string
			var db *sql.DB
			if site == "namesake" && os.Getenv(store.TestPostgresEnv) == "" {
				// A blocked query needs its own connection. The memory fixture has only one.
				var err error
				db, err = store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "namesakes.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
			} else if site == "year" || site == "namesake" {
				db = store.OpenTest(t)
				if site == "namesake" {
					// Open both PostgreSQL connections outside synctest. Their
					// driver timers must also be usable when the pool closes.
					db.SetConnMaxIdleTime(0)
					first, err := db.Conn(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					err = db.PingContext(t.Context())
					first.Close()
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, mode := range []string{"alone", "held", "failed", "cancelled"} {
				t.Run(mode, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						b := &searchBarrier{site: site, gate: make(chan struct{}), requests: map[string]bool{}}
						svc, title, closeStack := b.stack(t, db)
						defer closeStack()
						ctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						if mode != "alone" {
							if site == "ranking" {
								// The first pass schedules the detached instance build.
								// Hold the warm retry inside the actual ranking hook.
								rows, err := svc.SearchForKeep(ctx, title, "1080p")
								if !errors.Is(err, core.ErrSourceUnavailable) || len(rows) != 0 {
									t.Fatalf("cold ranking returned %d rows, err %v", len(rows), err)
								}
								synctest.Wait()
							}
							go func() { _, _ = svc.SearchForKeep(ctx, title, "1080p") }()
							synctest.Wait()
							if slices.Contains([]string{"cour", "year", "namesake", "ids", "ranking"}, site) && !b.real {
								t.Error("barrier missed the production dependency")
							}
							if !b.reached {
								close(b.gate)
								t.Fatal("no Keep request")
							}
							if mode == "cancelled" {
								cancel()
							}
							if mode != "held" {
								close(b.gate)
								synctest.Wait()
							}
						}
						play := func() string {
							got, err := svc.Resolve(core.WithExplicitPlay(t.Context()), core.ResolveRequest{Title: title, Client: core.ClientCaps{Product: "Plex Web", MaxHeight: 1080, VideoCodecs: []string{"h264"}}})
							var name string
							if got != nil {
								name = got.Release.Name
							}
							if name != tc.want || tc.want != "" && err != nil || tc.want == "" && !errors.Is(err, core.ErrNoCopyFound) {
								t.Errorf("Play returned %q, %v, want %q", name, err, tc.want)
							}
							b.mu.Lock()
							defer b.mu.Unlock()
							return fmt.Sprint(name, err, b.requests)
						}
						var result string
						go func() { result = play() }()
						synctest.Wait()
						if mode == "held" {
							if result == "" {
								t.Error("Play waited on Keep")
							}
							close(b.gate)
							synctest.Wait()
						}
						if mode == "alone" {
							baseline = result
							if !b.requests[site] {
								t.Fatalf("no Play request: %s", result)
							}
						}
						if result == "" || result != baseline {
							t.Fatalf("Play %q, alone %q", result, baseline)
						}
						b.requests = map[string]bool{}
						later := play()
						if mode == "alone" {
							laterBaseline = later
						}
						if later != laterBaseline {
							t.Fatalf("later Play %q, alone %q", later, laterBaseline)
						}
					})
				})
			}
		})
	}
}
