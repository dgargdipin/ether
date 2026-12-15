package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestHostPacerLearnsAndRelaxes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hosts := NewHostLimiter(0)
		p := hosts.pacer("https://example.com:443")
		if err := p.wait(t.Context(), paceForeground, 0); err != nil || p.interval != 0 {
			t.Fatalf("first request should go unpaced: %v", err)
		}
		p.noteThrottle()
		if shared := hosts.pacer("https://example.com:443"); shared != p || shared.interval <= 0 {
			t.Fatal("throttle did not teach the host a pacing rate")
		}
		if other := hosts.pacer("https://example.org:443"); other.interval != 0 {
			t.Fatal("throttle paced another origin")
		}
		learned := p.interval
		time.Sleep(paceQuietPeriod)
		if relaxed := p.shortInterval(time.Now()); relaxed <= 0 || relaxed >= learned {
			t.Fatal("pacer did not gradually relax after a quiet period")
		}
		time.Sleep(24 * time.Hour)
		if p.shortInterval(time.Now()) != 0 {
			t.Fatal("pacer did not return to unpaced")
		}
	})
}

func TestPacerCancelledContextReturnsImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p pacer
		p.noteHeader(time.Minute, paceQuietPeriod)
		if err := p.wait(t.Context(), paceForeground, 0); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := p.wait(ctx, paceForeground, 0); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		ctx, cancel = context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, ok := PacedRetryAfter(p.wait(ctx, paceForeground, 0)); !ok {
			t.Fatal("foreground turn beyond the deadline was not refused")
		}
	})
}

func TestCacheHitsBypassPacing(t *testing.T) {
	f := newFakeIndexer(t, "")
	c := New(testConfig(f.server.URL), nil, Options{})
	req := core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093"}, Title: "The Signal", Year: 1999}
	if _, err := c.Search(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	c.hosts.pacer(hostKey(f.server.URL)).noteHeader(time.Minute, paceQuietPeriod)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := c.Search(ctx, req); err != nil {
		t.Fatalf("cached search: %v", err)
	}
}

func TestPaceKeySeparatesProxyFeedsAndSharesDirectOrigins(t *testing.T) {
	cases := []struct {
		raw, cfg, want string
	}{
		// Direct indexers collapse to the host pacer across all standard API paths.
		{raw: "https://api.example.com", cfg: "https://api.example.com", want: "https://api.example.com:443"},
		{raw: "https://api.example.com/api?t=movie", cfg: "https://api.example.com/api", want: "https://api.example.com:443"},
		{raw: "https://api.example.com/api/v1/api", cfg: "https://api.example.com/api/v1/api/", want: "https://api.example.com:443"},
		{raw: "https://api.example.com/api/newznab?t=movie", cfg: "https://api.example.com/api/newznab/", want: "https://api.example.com:443"},
		{raw: "https://api.example.com/getnzb/123.nzb", cfg: "https://api.example.com/api/newznab", want: "https://api.example.com:443"},
		{raw: "http://zilean:8181/torznab/api?t=movie", cfg: "http://zilean:8181/torznab/api", want: "http://zilean:8181"},
		{raw: "http://zilean:8181/torznab/api?t=movie", cfg: "http://zilean:8181/torznab/", want: "http://zilean:8181"},

		// Prowlarr feeds isolate per feed path (including base paths and downloads).
		{raw: "http://prowlarr:9696/10/api?t=movie", cfg: "http://prowlarr:9696/10", want: "http://prowlarr:9696/10"},
		{raw: "http://prowlarr:9696/10/api?t=movie", cfg: "http://prowlarr:9696//10//API/", want: "http://prowlarr:9696/10"},
		{raw: "http://prowlarr:9696/19/download?id=1", cfg: "http://prowlarr:9696/19/api", want: "http://prowlarr:9696/19"},
		{raw: "https://arr.example.com/prowlarr/19/download?link=abc", cfg: "https://arr.example.com/prowlarr/19", want: "https://arr.example.com:443/prowlarr/19"},

		// Jackett feeds isolate per indexer and map /dl/<id>/ downloads back to the configured feed.
		{raw: "http://jackett:9117/api/v2.0/indexers/a/results/torznab/api", cfg: "http://jackett:9117/api/v2.0/indexers/a/results/torznab/", want: "http://jackett:9117/api/v2.0/indexers/a/results/torznab"},
		{raw: "http://jackett:9117/api/v2.0/indexers/b/results/torznab/api", cfg: "http://jackett:9117/api/v2.0/indexers/b/results/torznab/", want: "http://jackett:9117/api/v2.0/indexers/b/results/torznab"},
		{raw: "http://jackett:9117/dl/a/?jackett_apikey=secret&path=1", cfg: "http://jackett:9117/api/v2.0/indexers/a/results/torznab/api", want: "http://jackett:9117/api/v2.0/indexers/a/results/torznab"},

		// NZBHydra2 serves many indexers from one /api (or /<base>/api) and stays on one pacer.
		{raw: "http://nzbhydra:5076/api?t=movie", cfg: "http://nzbhydra:5076/api", want: "http://nzbhydra:5076"},
		{raw: "http://nzbhydra:5076/getnzb/api/123", cfg: "http://nzbhydra:5076/api", want: "http://nzbhydra:5076"},
		{raw: "http://nzbhydra:5076/torznab/api?t=movie", cfg: "http://nzbhydra:5076/torznab/api", want: "http://nzbhydra:5076"},
		{raw: "http://nzbhydra:5076/nzbhydra/getnzb/api/123", cfg: "http://nzbhydra:5076/nzbhydra/api", want: "http://nzbhydra:5076/nzbhydra"},

		// Stremio addons carry user config/secrets in the path and must stay host-scoped.
		{raw: "stremio://torrentio.strem.fun/providers=yts|realdebrid=secret/manifest.json", cfg: "stremio://torrentio.strem.fun/providers=yts|realdebrid=secret/manifest.json", want: "https://torrentio.strem.fun:443"},
		{raw: "https://torrentio.strem.fun/providers=yts/stream/movie/tt0133093.json", cfg: "https://torrentio.strem.fun/providers=yts/manifest.json", want: "https://torrentio.strem.fun:443"},

		// Off-origin download links use the download host's own origin.
		{raw: "https://cdn.other.net/file.nzb", cfg: "http://prowlarr:9696/19", want: "https://cdn.other.net:443"},
	}
	for _, tc := range cases {
		if got := paceKey(tc.raw, tc.cfg); got != tc.want {
			t.Fatalf("paceKey(%q, %q) = %q, want %q", tc.raw, tc.cfg, got, tc.want)
		}
	}
	stremioClient := New(config.Indexer{ID: "stremio-1", Kind: config.IndexerKindStremio, URL: "https://addon.example/custom/config-blob"}, nil, Options{})
	if got, want := stremioClient.paceKey("https://addon.example/custom/config-blob/stream/movie/tt1.json"), "https://addon.example:443"; got != want {
		t.Fatalf("Stremio client.paceKey = %q, want %q", got, want)
	}
}

func TestProxyFeedThrottleDoesNotPaceSiblingFeed(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1/api":
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		case "/2/api":
			if r.URL.Query().Get("t") == "get" {
				fmt.Fprint(w, fakeNZB)
				return
			}
			fmt.Fprint(w, loadFixture(t, "movie.xml", srv.URL+"/2"))
		case "/2/nzb":
			fmt.Fprint(w, fakeNZB)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	hosts := NewHostLimiter(0)
	cfg1 := testConfig(srv.URL + "/1")
	cfg1.ID = "prowlarr-1"
	cfg2 := testConfig(srv.URL + "/2")
	cfg2.ID = "prowlarr-2"
	c1 := New(cfg1, nil, Options{HostLimiter: hosts})
	c2 := New(cfg2, nil, Options{HostLimiter: hosts})

	req := core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093"}, Title: "The Signal", Year: 1999}
	if _, err := c1.Search(t.Context(), req); err == nil {
		t.Fatal("feed 1 search unexpectedly succeeded")
	}

	p1 := hosts.pacer(c1.paceKey(cfg1.URL))
	p2 := hosts.pacer(c2.paceKey(cfg2.URL))
	if p1 == p2 {
		t.Fatal("proxy feeds shared the same pacer instance")
	}
	if p1.interval <= 0 {
		t.Fatalf("feed 1 pacer interval = %v, want > 0 after 429", p1.interval)
	}
	if p2.interval != 0 {
		t.Fatalf("feed 2 pacer interval = %v, want 0", p2.interval)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	rels, err := c2.Search(ctx, req)
	if err != nil || len(rels) == 0 {
		t.Fatalf("sibling feed search failed under feed 1 throttle: rels=%d err=%v", len(rels), err)
	}
	body, err := c2.FetchNZB(ctx, rels[0])
	if err != nil || len(body) == 0 {
		t.Fatalf("sibling feed FetchNZB failed under feed 1 throttle: len=%d err=%v", len(body), err)
	}
}

func TestProxyDownloadThrottleAndDailyQuotaStayPerFeed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1/api":
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/></searching><newznab:apilimits apimax="120" grabmax="50"/></caps>`)
		case "/1/download":
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		case "/2/api":
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/></searching></caps>`)
		case "/2/download":
			fmt.Fprint(w, fakeNZB)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	hosts := NewHostLimiter(0)
	cfg1 := testConfig(srv.URL + "/1")
	cfg1.ID = "prowlarr-1"
	cfg2 := testConfig(srv.URL + "/2")
	cfg2.ID = "prowlarr-2"
	c1 := New(cfg1, nil, Options{HostLimiter: hosts})
	c2 := New(cfg2, nil, Options{HostLimiter: hosts})

	if _, err := c1.fetchCaps(t.Context()); err != nil {
		t.Fatalf("feed 1 caps: %v", err)
	}
	if _, err := c2.fetchCaps(t.Context()); err != nil {
		t.Fatalf("feed 2 caps: %v", err)
	}
	if _, err := c1.FetchNZB(t.Context(), core.Release{ID: "r1", Name: "r1", NZBURL: srv.URL + "/1/download?id=1"}); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("feed 1 download 429: got %v, want budget exhausted", err)
	}
	if body, err := c2.FetchNZB(t.Context(), core.Release{ID: "r2", Name: "r2", NZBURL: srv.URL + "/2/download?id=2"}); err != nil || len(body) == 0 {
		t.Fatalf("feed 2 download failed after feed 1 download 429: len=%d err=%v", len(body), err)
	}

	p1 := hosts.pacer(c1.paceKey(cfg1.URL))
	p2 := hosts.pacer(c2.paceKey(cfg2.URL))
	if p1.interval <= 0 || p1.daily.interval <= 0 {
		t.Fatalf("feed 1 pacer missing learned throttle or daily quota: interval=%v daily=%v", p1.interval, p1.daily.interval)
	}
	if p2.interval != 0 || p2.daily.interval != 0 {
		t.Fatalf("feed 2 pacer polluted by feed 1: interval=%v daily=%v", p2.interval, p2.daily.interval)
	}
}

func TestHostLimiterPrunesOnReloadAndBoundsUnpacedKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hosts := NewHostLimiter(0)
		cfg1 := testConfig("http://prowlarr.local:9696/1")
		cfg1.ID = "prowlarr-1"
		cfg2 := testConfig("http://prowlarr.local:9696/2")
		cfg2.ID = "prowlarr-2"
		m := NewManager(nil, []config.Indexer{cfg1, cfg2}, Options{HostLimiter: hosts})

		k1 := m.Clients()[0].paceKey(cfg1.URL)
		k2 := m.Clients()[1].paceKey(cfg2.URL)
		hosts.pacer(k1).noteThrottle()
		hosts.pacer(k2).noteDailyLimit(200)

		// Removing feed 1 via Reload drops its pacer while keeping feed 2's.
		m.Reload([]config.Indexer{cfg2})
		hosts.mu.Lock()
		_, has1 := hosts.pacers[k1]
		_, has2 := hosts.pacers[k2]
		hosts.mu.Unlock()
		if has1 {
			t.Fatalf("removed feed key %q remained in HostLimiter.pacers after Reload", k1)
		}
		if !has2 {
			t.Fatalf("active feed key %q was unexpectedly pruned on Reload", k2)
		}

		// A burst of distinct off-origin hosts stays bounded and never evicts an actively paced feed.
		for i := range maxUnpacedPacers + 100 {
			p := hosts.pacer(fmt.Sprintf("https://cdn-%d.example.net:443", i))
			_ = p.wait(t.Context(), paceForeground, 0)
			time.Sleep(time.Millisecond)
		}
		hosts.mu.Lock()
		total := len(hosts.pacers)
		_, stillHas2 := hosts.pacers[k2]
		hosts.mu.Unlock()
		if total > maxUnpacedPacers+2 {
			t.Fatalf("HostLimiter.pacers grew unbounded: len=%d, want <= %d", total, maxUnpacedPacers+2)
		}
		if !stillHas2 {
			t.Fatalf("actively paced feed %q was evicted during unpaced sweep", k2)
		}
	})
}
