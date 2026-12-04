package newznab

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestRequestTimeoutResolution(t *testing.T) {
	tests := []struct {
		name string
		cfg  config.Indexer
		opts Options
		want time.Duration
	}{
		{
			name: "standard indexer uses defaultHTTPTimeout",
			cfg:  config.Indexer{ID: "nzbgeek", Name: "NZBgeek", URL: "https://api.nzbgeek.info"},
			want: defaultHTTPTimeout,
		},
		{
			name: "prowlarr ID prefix uses prowlarrHTTPTimeout",
			cfg:  config.Indexer{ID: "prowlarr-228288ac223f-3", Name: "Prowlarr / omgwtfnzbs [228288ac223f:3]", URL: "http://prowlarr:9696/3"},
			want: prowlarrHTTPTimeout,
		},
		{
			name: "prowlarr import metadata uses prowlarrHTTPTimeout",
			cfg:  config.Indexer{ID: "custom-id", Name: "Imported", URL: "http://prowlarr:9696/3", ProwlarrImport: &config.IndexerImport{Enabled: true}},
			want: prowlarrHTTPTimeout,
		},
		{
			name: "Options.RequestTimeout overrides default and prowlarr",
			cfg:  config.Indexer{ID: "prowlarr-228288ac223f-3", Name: "Prowlarr / omgwtfnzbs", URL: "http://prowlarr:9696/3"},
			opts: Options{RequestTimeout: 45 * time.Second},
			want: 45 * time.Second,
		},
		{
			name: "config TimeoutSeconds overrides Options.RequestTimeout",
			cfg:  config.Indexer{ID: "prowlarr-228288ac223f-3", Name: "Prowlarr / omgwtfnzbs", URL: "http://prowlarr:9696/3", TimeoutSeconds: 90},
			opts: Options{RequestTimeout: 45 * time.Second},
			want: 90 * time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := New(tc.cfg, nil, tc.opts)
			if got := c.requestTimeout(); got != tc.want {
				t.Fatalf("requestTimeout() = %s, want %s", got, tc.want)
			}
			if tc.opts.HTTPClient == nil && c.guarded.Timeout != tc.want {
				t.Fatalf("c.guarded.Timeout = %s, want %s", c.guarded.Timeout, tc.want)
			}
		})
	}
}

func TestBackgroundBreakerToleratesMoreSlowTimeouts(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	c := New(config.Indexer{
		ID:      "prowlarr-228288ac223f-3",
		Name:    "Prowlarr / omgwtfnzbs [228288ac223f:3]",
		URL:     "http://prowlarr.local:9696/3",
		Enabled: true,
	}, nil, Options{
		Now: func() time.Time { return now },
	})

	bgCtx := core.WithBackgroundBudget(context.Background(), func(context.Context, string, string, int64) error { return nil })
	timeoutErr := context.DeadlineExceeded

	// First breakerThreshold (3) background timeouts must NOT pause background search.
	for i := range breakerThreshold {
		_, err := c.guardSearch(bgCtx, c.cfg.URL, true, c.requestTimeout(), func(context.Context) ([]core.Release, error) {
			return nil, timeoutErr
		})
		if !errors.Is(err, timeoutErr) {
			t.Fatalf("attempt %d: err = %v, want %v", i+1, err, timeoutErr)
		}
		if pausedErr := c.searchPaused(bgCtx); pausedErr != nil {
			t.Fatalf("attempt %d: background search paused prematurely: %v", i+1, pausedErr)
		}
	}

	// Remaining failures up to backgroundBreakerThreshold trip the background breaker.
	for i := breakerThreshold; i < backgroundBreakerThreshold; i++ {
		_, err := c.guardSearch(bgCtx, c.cfg.URL, true, c.requestTimeout(), func(context.Context) ([]core.Release, error) {
			return nil, timeoutErr
		})
		if !errors.Is(err, timeoutErr) {
			t.Fatalf("attempt %d: err = %v, want %v", i+1, err, timeoutErr)
		}
	}

	if err := c.searchPaused(bgCtx); !errors.Is(err, ErrIndexerPaused) {
		t.Fatalf("after %d background timeouts: searchPaused(bg) = %v, want ErrIndexerPaused", backgroundBreakerThreshold, err)
	}
	// Foreground searches must remain unpaused.
	if err := c.searchPaused(context.Background()); err != nil {
		t.Fatalf("foreground search was paused by background timeouts: %v", err)
	}
}

func TestAdaptiveTimeoutRespectsProwlarrAndExplicitFloors(t *testing.T) {
	tests := []struct {
		name         string
		cfg          config.Indexer
		opts         Options
		wantAdaptive time.Duration
		wantMinLimit time.Duration // minimum deadline remaining when guardSearch runs do(ctx)
	}{
		{
			name:         "standard indexer clamps to adaptiveFloor after fast responses",
			cfg:          config.Indexer{ID: "nzbgeek", Name: "NZBgeek", URL: "https://api.nzbgeek.info"},
			wantAdaptive: adaptiveFloor,
			wantMinLimit: adaptiveFloor - time.Second,
		},
		{
			name:         "prowlarr ID prefix keeps prowlarrAdaptiveFloor after fast responses",
			cfg:          config.Indexer{ID: "prowlarr-228288ac223f-3", Name: "Prowlarr / NZBFinder", URL: "http://prowlarr:9696/3"},
			wantAdaptive: prowlarrAdaptiveFloor,
			wantMinLimit: prowlarrAdaptiveFloor - time.Second,
		},
		{
			name:         "prowlarr import metadata keeps prowlarrAdaptiveFloor after fast responses",
			cfg:          config.Indexer{ID: "custom-id", Name: "Prowlarr / omgwtfnzbs", URL: "http://prowlarr:9696/4", ProwlarrImport: &config.IndexerImport{Enabled: true}},
			wantAdaptive: prowlarrAdaptiveFloor,
			wantMinLimit: prowlarrAdaptiveFloor - time.Second,
		},
		{
			name:         "explicit TimeoutSeconds is never clamped by adaptive timeout",
			cfg:          config.Indexer{ID: "nzbgeek", Name: "NZBgeek", URL: "https://api.nzbgeek.info", TimeoutSeconds: 45},
			wantAdaptive: 0,
		},
		{
			name:         "prowlarr with explicit TimeoutSeconds is never clamped by adaptive timeout",
			cfg:          config.Indexer{ID: "prowlarr-228288ac223f-3", Name: "Prowlarr / omgwtfnzbs", URL: "http://prowlarr:9696/3", TimeoutSeconds: 60},
			wantAdaptive: 0,
		},
		{
			name:         "explicit Options.RequestTimeout is never clamped by adaptive timeout",
			cfg:          config.Indexer{ID: "nzbgeek", Name: "NZBgeek", URL: "https://api.nzbgeek.info"},
			opts:         Options{RequestTimeout: 30 * time.Second},
			wantAdaptive: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := New(tc.cfg, nil, tc.opts)
			// Seed enough fast responses to establish a low p95 (~50ms).
			for range minLatencySamples {
				_, err := c.guardSearch(context.Background(), c.cfg.URL, true, c.requestTimeout(), func(context.Context) ([]core.Release, error) {
					return nil, nil
				})
				if err != nil {
					t.Fatalf("seed search: %v", err)
				}
			}
			// Inject fast samples directly so p95 is well below 1s regardless of test CPU speed.
			c.br.mu.Lock()
			for i := range minLatencySamples {
				c.br.samples[i] = 50 * time.Millisecond
			}
			c.br.n = minLatencySamples
			c.br.mu.Unlock()

			got := c.br.timeout(c.requestTimeout(), c.adaptiveFloor())
			if got != tc.wantAdaptive {
				t.Fatalf("br.timeout(%s, %s) = %s, want %s", c.requestTimeout(), c.adaptiveFloor(), got, tc.wantAdaptive)
			}

			// Verify the deadline passed into do(ctx) by guardSearch matches expectations.
			_, err := c.guardSearch(context.Background(), c.cfg.URL, true, c.requestTimeout(), func(ctx context.Context) ([]core.Release, error) {
				deadline, hasDeadline := ctx.Deadline()
				if tc.wantAdaptive == 0 {
					if hasDeadline {
						t.Fatalf("unexpected adaptive deadline %s when adaptive timeout should be disabled", time.Until(deadline))
					}
					return nil, nil
				}
				if !hasDeadline {
					t.Fatalf("expected adaptive deadline >= %s, got none", tc.wantMinLimit)
				}
				if rem := time.Until(deadline); rem < tc.wantMinLimit {
					t.Fatalf("adaptive deadline remaining = %s, want >= %s", rem, tc.wantMinLimit)
				}
				return nil, nil
			})
			if err != nil {
				t.Fatalf("guarded search: %v", err)
			}
		})
	}
}

func TestRequestTimeoutCappedAgainstOverflow(t *testing.T) {
	want := time.Duration(config.MaxIndexerTimeoutSeconds) * time.Second
	for _, huge := range []int{config.MaxIndexerTimeoutSeconds + 1, 1_000_000, math.MaxInt} {
		c := New(config.Indexer{
			ID:             "huge",
			Name:           "HugeTimeout",
			URL:            "https://indexer.example",
			TimeoutSeconds: huge,
		}, nil, Options{})
		if got := c.requestTimeout(); got != want {
			t.Fatalf("TimeoutSeconds=%d: requestTimeout() = %s, want %s", huge, got, want)
		}
		if got := c.adaptiveFloor(); got != want {
			t.Fatalf("TimeoutSeconds=%d: adaptiveFloor() = %s, want %s", huge, got, want)
		}
		if c.searchClient().Timeout != want {
			t.Fatalf("TimeoutSeconds=%d: searchClient().Timeout = %s, want %s", huge, c.searchClient().Timeout, want)
		}
	}
}

func TestUpdateConfigTimeoutTakesEffectImmediately(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer srv.Close()

	cfg := config.Indexer{
		ID:             "live-edit",
		Name:           "LiveEdit",
		URL:            srv.URL,
		Enabled:        true,
		TimeoutSeconds: 30,
	}
	c := New(cfg, nil, Options{HTTPClient: srv.Client()})
	if got := c.searchClient().Timeout; got != 30*time.Second {
		t.Fatalf("initial searchClient().Timeout = %s, want 30s", got)
	}

	// Lower timeout live from 30s to 1s and confirm the next search stops around 1s.
	cfg.TimeoutSeconds = 1
	c.UpdateConfig(cfg)
	if got := c.searchClient().Timeout; got != time.Second {
		t.Fatalf("updated searchClient().Timeout = %s, want 1s", got)
	}

	start := time.Now()
	_, err := c.Search(context.Background(), core.SearchRequest{Title: "Matrix"})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error from slow server")
	}
	if elapsed > 4*time.Second {
		t.Fatalf("live timeout edit did not take effect: elapsed = %s, want ~1s", elapsed)
	}
}

func TestSlowServerStopsWithinOverallDeadline(t *testing.T) {
	// With TimeoutSeconds=1 and no caller deadline, caps + primary + fallback
	// must share one fixed ~1s overall budget rather than each getting its own
	// 1s timeout (which would take 2-3s).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(600 * time.Millisecond):
		}
		if r.URL.Query().Get("t") == "caps" {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<caps><searching><search available="yes"/><movie-search available="yes" supportedParams="q,imdbid"/></searching></caps>`))
			return
		}
		// Primary search returns 404 to trigger /api/newznab fallback, or empty
		// to trigger title fallback — either way the next hop would exceed 1s.
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := New(config.Indexer{
		ID:             "overall-budget",
		Name:           "OverallBudget",
		URL:            srv.URL,
		Enabled:        true,
		TimeoutSeconds: 1,
	}, nil, Options{HTTPClient: srv.Client()})

	start := time.Now()
	_, err := c.Search(context.Background(), core.SearchRequest{
		Title:    "Dune",
		IDs:      core.IDs{IMDB: "tt1160419"},
		Category: "movie",
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected overall deadline error from slow multi-hop search")
	}
	if elapsed > 1600*time.Millisecond {
		t.Fatalf("search exceeded single 1s overall budget across caps/primary/fallback: elapsed = %s", elapsed)
	}
}

func TestPlaybackCeilingVsBackgroundContinuationForProwlarr(t *testing.T) {
	c := New(config.Indexer{
		ID:      "prowlarr-1",
		Name:    "Prowlarr / Slow",
		URL:     "http://prowlarr.local:9696/1",
		Enabled: true,
	}, nil, Options{})

	// Foreground playback passes its own 30s ceiling; that ceiling wins over the
	// 60s Prowlarr default.
	playCtx, playCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer playCancel()
	if _, err := c.guardSearch(playCtx, c.cfg.URL, true, c.requestTimeout(), func(ctx context.Context) ([]core.Release, error) {
		dl, ok := ctx.Deadline()
		if !ok {
			t.Fatal("expected playback deadline on context")
		}
		if rem := time.Until(dl); rem > 31*time.Second {
			t.Fatalf("playback deadline = %s, want <= 30s ceiling", rem)
		}
		return nil, nil
	}); err != nil {
		t.Fatalf("playback guardSearch: %v", err)
	}

	// Background continuation without a 30s caller ceiling gets the full
	// Prowlarr requestTimeout (60s) on the client.
	if got := c.searchClient().Timeout; got != prowlarrHTTPTimeout {
		t.Fatalf("background Prowlarr searchClient().Timeout = %s, want %s", got, prowlarrHTTPTimeout)
	}
}

func TestProwlarrDetachedSearchOutlivesStandardCeiling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		searchDone := make(chan error, 1)
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := `<rss><channel></channel></rss>`
			if r.URL.Query().Get("t") == "caps" {
				body = `<caps><searching><search available="yes"/></searching></caps>`
			} else {
				select {
				case <-r.Context().Done():
					searchDone <- r.Context().Err()
					return nil, r.Context().Err()
				case <-time.After(31 * time.Second):
					searchDone <- nil
				}
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		manager := NewManager(nil, []config.Indexer{{
			ID: "prowlarr-1", URL: "http://prowlarr.local/1", Enabled: true,
		}}, Options{})
		defer manager.Close()
		// Use fake-clock HTTP without opening a real socket.
		manager.Clients()[0].guarded = client

		res, err := manager.SearchWithOptions(t.Context(),
			core.SearchRequest{Title: "Dune", Category: "movie"},
			SearchOptions{WaitTimeout: time.Second})
		if err != nil || len(res.Pending) != 1 {
			t.Fatalf("expected one pending indexer: %+v, %v", res, err)
		}
		if err := <-searchDone; err != nil {
			t.Fatalf("detached Prowlarr request did not survive 31s: %v", err)
		}
	})
}

// budgetServer answers caps and the imdbid primary query at once with an
// empty result, and holds every other (fallback) query until the client
// goes away, counting how many fallback requests arrived.
func budgetServer(t *testing.T, fallbacks *atomic.Int32) *httptest.Server {
	return budgetServerDelayed(t, fallbacks, 0)
}

// budgetServerDelayed is budgetServer with the imdbid primary answering after
// primaryDelay, so part of the budget is spent before the fallback hop.
func budgetServerDelayed(t *testing.T, fallbacks *atomic.Int32, primaryDelay time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case q.Get("t") == "caps":
			_, _ = w.Write([]byte(`<caps><searching><search available="yes"/><movie-search available="yes" supportedParams="q,imdbid"/></searching></caps>`))
		case q.Get("imdbid") != "":
			select {
			case <-time.After(primaryDelay):
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte(`<rss><channel></channel></rss>`))
		default:
			fallbacks.Add(1)
			<-r.Context().Done()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func budgetClient(srv *httptest.Server, budget time.Duration) *Client {
	return New(config.Indexer{ID: "budget", Name: "Budget", URL: srv.URL, Enabled: true},
		nil, Options{HTTPClient: srv.Client(), RequestTimeout: budget})
}

var budgetReq = core.SearchRequest{
	Title: "Dune",
	IDs:   core.IDs{IMDB: "tt1160419"},
	Type:  core.MediaMovie,
	Year:  2021,
}

func breakerFailures(c *Client) int {
	c.br.mu.Lock()
	defer c.br.mu.Unlock()
	return c.br.failures
}

func TestSearchBudgetExpiringInFallbackHopCountsAgainstBreaker(t *testing.T) {
	var fallbacks atomic.Int32
	srv := budgetServerDelayed(t, &fallbacks, 150*time.Millisecond)
	c := budgetClient(srv, 400*time.Millisecond)

	start := time.Now()
	_, err := c.Search(context.Background(), budgetReq)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected the overall budget to end the search with an error")
	}
	if fallbacks.Load() == 0 {
		t.Fatal("search never reached the fallback hop; the test proves nothing")
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("search ran %s, want one ~400ms budget", elapsed)
	}
	if got := breakerFailures(c); got != 1 {
		t.Fatalf("breaker failures = %d, want 1: the indexer's own timeout must count", got)
	}
}

func TestSearchCallerCancelInFallbackHopStaysNeutral(t *testing.T) {
	var fallbacks atomic.Int32
	srv := budgetServer(t, &fallbacks)
	c := budgetClient(srv, 10*time.Second)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	go func() {
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for fallbacks.Load() == 0 {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
		// Simulate another request failing while this fallback is in flight.
		c.br.mu.Lock()
		c.br.failures = 1
		c.br.mu.Unlock()
		cancel()
	}()
	if _, err := c.Search(ctx, budgetReq); !errors.Is(err, context.Canceled) {
		t.Fatalf("search error = %v, want caller cancellation", err)
	}
	if got := breakerFailures(c); got != 1 {
		t.Fatalf("breaker failures = %d, want 1: caller cancellation is neutral", got)
	}
}

func TestSearchShorterCallerDeadlineStaysNeutral(t *testing.T) {
	var fallbacks atomic.Int32
	srv := budgetServer(t, &fallbacks)
	c := budgetClient(srv, 10*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := c.Search(ctx, budgetReq); err == nil {
		t.Fatal("expected an error at the caller's deadline")
	}
	if fallbacks.Load() == 0 {
		t.Fatal("search never reached the fallback hop")
	}
	if got := breakerFailures(c); got != 0 {
		t.Fatalf("breaker failures = %d, want 0: a caller's shorter deadline is not the indexer's timeout", got)
	}
}

func TestSearchRescueHasOneOverallBudget(t *testing.T) {
	t.Run("indexer deadline", func(t *testing.T) { testSearchRescueBudget(t, false) })
	t.Run("manager deadline", func(t *testing.T) { testSearchRescueBudget(t, true) })
}

func testSearchRescueBudget(t *testing.T, inherited bool) {
	t.Helper()
	// A slow caps request eats most of the budget, then every rescue query
	// stalls. Without one shared budget each query would get its own full
	// request timeout; with it the whole rescue ends at the budget, and the
	// single deadline counts once against the breaker (not once per query).
	const capsDelay, budget = 400 * time.Millisecond, 600 * time.Millisecond
	var queries atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("t") == "caps" {
			time.Sleep(capsDelay)
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<caps><searching><search available="yes"/><movie-search available="yes" supportedParams="q,imdbid"/></searching></caps>`))
			return
		}
		queries.Add(1)
		<-r.Context().Done()
	}))
	defer srv.Close()
	c := budgetClient(srv, budget)

	ctx := t.Context()
	if inherited {
		c = budgetClient(srv, 2*time.Second)
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, budget, errSearchCeiling)
		defer cancel()
	}
	start := time.Now()
	rescueReq := budgetReq
	rescueReq.AlternativeTitles = []string{"Dune Part One", "Dune 2021 Extended"}
	_, err := c.SearchRescue(ctx, rescueReq)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected the rescue budget to end the search with an error")
	}
	if queries.Load() < 2 {
		t.Fatalf("rescue issued %d stalled queries, want several", queries.Load())
	}
	if elapsed > budget+150*time.Millisecond {
		t.Fatalf("rescue ran %s, want one %s budget (caps %s + stalled queries)", elapsed, budget, capsDelay)
	}
	if got := breakerFailures(c); got != 1 {
		t.Fatalf("breaker failures = %d, want exactly 1 for one expired budget", got)
	}
}

func TestSearchBudgetExpiringDuringCapsCountsOnce(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	for name, run := range map[string]func(*Client) error{
		"search": func(c *Client) error { _, err := c.Search(context.Background(), budgetReq); return err },
		"rescue": func(c *Client) error { _, err := c.SearchRescue(context.Background(), budgetReq); return err },
	} {
		t.Run(name, func(t *testing.T) {
			c := budgetClient(srv, 300*time.Millisecond)
			if err := run(c); err == nil {
				t.Fatal("expected an error from a stalled caps request")
			}
			if got := breakerFailures(c); got != 1 {
				t.Fatalf("breaker failures = %d, want 1 for a budget that expired during caps", got)
			}
		})
	}
}

func TestSearchCallerCancelDuringCapsStaysNeutral(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	c := budgetClient(srv, 10*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := c.Search(ctx, budgetReq); err == nil {
		t.Fatal("expected an error at the caller's deadline")
	}
	if got := breakerFailures(c); got != 0 {
		t.Fatalf("breaker failures = %d, want 0 for a caller leaving during caps", got)
	}
}

func TestBackgroundCeilingBeatsLongerIndexerBudget(t *testing.T) {
	// A caller (playback's source resolve) sets a 300ms background ceiling;
	// the indexer's own budget is 10s. The ceiling is the shorter, so it is
	// the one that applies, and it still counts as the indexer's timeout.
	var fallbacks atomic.Int32
	srv := budgetServer(t, &fallbacks)
	m := NewManager(nil, []config.Indexer{{ID: "budget", Name: "Budget", URL: srv.URL, Enabled: true, TimeoutSeconds: 10}},
		Options{HTTPClient: srv.Client()})
	defer m.Close()

	start := time.Now()
	res, err := m.SearchWithOptions(context.Background(), budgetReq, core.IndexerSearchOptions{
		BackgroundTimeout: 300 * time.Millisecond,
		WaitTimeout:       time.Second,
	})
	elapsed := time.Since(start)
	_ = err
	if elapsed > 2*time.Second {
		t.Fatalf("search ran %s; the 300ms ceiling should have applied, not the 10s indexer budget", elapsed)
	}
	found := false
	for _, st := range res.Indexers {
		if st.IndexerID == "budget" {
			found = true
			if st.Status != core.IndexerStatusTimedOut {
				t.Fatalf("status = %q, want %q", st.Status, core.IndexerStatusTimedOut)
			}
		}
	}
	if !found {
		t.Fatalf("no status for the indexer: %+v", res.Indexers)
	}
}
