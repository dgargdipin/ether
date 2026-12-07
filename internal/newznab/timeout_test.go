package newznab

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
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
		if c.searchClient(t.Context()).Timeout != want {
			t.Fatalf("TimeoutSeconds=%d: searchClient().Timeout = %s, want %s", huge, c.searchClient(t.Context()).Timeout, want)
		}
	}
}

func TestUpdateConfigTimeoutTakesEffectImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := budgetIndexer()
		cfg.TimeoutSeconds = 30
		c := New(cfg, nil, Options{})
		c.guarded.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		if got := c.searchClient(t.Context()).Timeout; got != 30*time.Second {
			t.Fatalf("initial searchClient().Timeout = %s, want 30s", got)
		}

		cfg.TimeoutSeconds = 1
		c.UpdateConfig(cfg)
		if got := c.searchClient(t.Context()).Timeout; got != time.Second {
			t.Fatalf("updated searchClient().Timeout = %s, want 1s", got)
		}
		started := time.Now()
		_, err := c.Search(t.Context(), budgetReq)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) != time.Second {
			t.Fatalf("search returned %v after %s, want deadline after the updated 1s timeout", err, time.Since(started))
		}
	})
}

func TestSlowServerStopsWithinOverallDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := budgetIndexer()
		cfg.TimeoutSeconds = 1
		c := New(cfg, nil, Options{})
		var queries atomic.Int32
		c.guarded.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			isCaps := r.URL.Query().Get("t") == "caps"
			if !isCaps {
				queries.Add(1)
			}
			timer := time.NewTimer(600 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-timer.C:
			}
			if isCaps {
				return budgetResponse(budgetCaps), nil
			}
			return &http.Response{StatusCode: http.StatusNotFound}, nil
		})
		started := time.Now()
		_, err := c.Search(t.Context(), budgetReq)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) != time.Second {
			t.Fatalf("search returned %v after %s, want deadline after one shared second", err, time.Since(started))
		}
		if queries.Load() == 0 {
			t.Fatal("caps must leave enough budget for a search request to start")
		}
	})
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
	if got := c.searchClient(t.Context()).Timeout; got != prowlarrHTTPTimeout {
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

const budgetCaps = `<caps><searching><search available="yes"/><movie-search available="yes" supportedParams="q,imdbid"/></searching></caps>`

func budgetResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/xml"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func budgetIndexer() config.Indexer {
	return config.Indexer{ID: "budget", Name: "Budget", URL: "http://127.0.0.1:18001", Enabled: true}
}

func budgetClient(budget time.Duration, transport roundTripFunc) *Client {
	c := New(budgetIndexer(), nil, Options{RequestTimeout: budget})
	// Virtual time cannot advance while a real socket is in use.
	c.guarded.Transport = transport
	return c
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

func budgetFallback(onFallback func(), primaryDelay time.Duration) roundTripFunc {
	return func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		switch {
		case q.Get("t") == "caps":
			return budgetResponse(budgetCaps), nil
		case q.Get("imdbid") != "":
			time.Sleep(primaryDelay)
			return budgetResponse(`<rss><channel></channel></rss>`), nil
		default:
			onFallback()
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
	}
}

func TestSearchBudgetExpiringInFallbackHopCountsAgainstBreaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fallbacks atomic.Int32
		const budget = 4 * time.Second
		c := budgetClient(budget, budgetFallback(func() { fallbacks.Add(1) }, 2*time.Second))
		started := time.Now()
		_, err := c.Search(t.Context(), budgetReq)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) != budget {
			t.Fatalf("search returned %v after %s, want deadline after %s", err, time.Since(started), budget)
		}
		if fallbacks.Load() == 0 || breakerFailures(c) != 1 {
			t.Fatalf("fallbacks = %d, breaker failures = %d, want a stalled fallback and one failure", fallbacks.Load(), breakerFailures(c))
		}
	})
}

func TestSearchCallerCancelInFallbackHopStaysNeutral(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var c *Client
		c = budgetClient(10*time.Second, budgetFallback(func() {
			// Simulate another request failing while this fallback is in flight.
			c.br.mu.Lock()
			c.br.failures = 1
			c.br.mu.Unlock()
			cancel()
		}, 0))
		if _, err := c.Search(ctx, budgetReq); !errors.Is(err, context.Canceled) {
			t.Fatalf("search error = %v, want caller cancellation", err)
		}
		if got := breakerFailures(c); got != 1 {
			t.Fatalf("breaker failures = %d, want 1: caller cancellation is neutral", got)
		}
	})
}

func TestSearchShorterCallerDeadlineStaysNeutral(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fallbacks atomic.Int32
		c := budgetClient(10*time.Second, budgetFallback(func() { fallbacks.Add(1) }, 0))
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := c.Search(ctx, budgetReq); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("search error = %v, want caller deadline", err)
		}
		if fallbacks.Load() == 0 || breakerFailures(c) != 0 {
			t.Fatalf("fallbacks = %d, breaker failures = %d, want a stalled fallback and no failure", fallbacks.Load(), breakerFailures(c))
		}
	})
}

func TestSearchRescueHasOneOverallBudget(t *testing.T) {
	t.Run("indexer deadline", func(t *testing.T) { testSearchRescueBudget(t, false) })
	t.Run("manager deadline", func(t *testing.T) { testSearchRescueBudget(t, true) })
}

func testSearchRescueBudget(t *testing.T, inherited bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		// Caps spends most of the budget, then several rescue queries stall.
		const capsDelay, budget = 4 * time.Second, 6 * time.Second
		var queries atomic.Int32
		transport := func(r *http.Request) (*http.Response, error) {
			if r.URL.Query().Get("t") == "caps" {
				time.Sleep(capsDelay)
				return budgetResponse(budgetCaps), nil
			}
			queries.Add(1)
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		ctx := t.Context()
		indexerBudget := budget
		if inherited {
			indexerBudget = 20 * time.Second
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeoutCause(ctx, budget, errSearchCeiling)
			defer cancel()
		}
		c := budgetClient(indexerBudget, transport)
		req := budgetReq
		req.AlternativeTitles = []string{"Dune Part One", "Dune 2021 Extended"}
		started := time.Now()
		_, err := c.SearchRescue(ctx, req)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) != budget {
			t.Fatalf("rescue returned %v after %s, want deadline after %s", err, time.Since(started), budget)
		}
		if queries.Load() < 2 || breakerFailures(c) != 1 {
			t.Fatalf("queries = %d, breaker failures = %d, want several stalled queries and one failure", queries.Load(), breakerFailures(c))
		}
	})
}

func TestSearchRescueKeepsCompletedQueryAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, log := core.WithSearchLog(t.Context())
		ctx, coverage := core.WithSearchCoverage(ctx)
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		c := budgetClient(10*time.Second, func(r *http.Request) (*http.Response, error) {
			switch q := r.URL.Query(); {
			case q.Get("t") == "caps":
				return budgetResponse(budgetCaps), nil
			case q.Get("q") == "Dune":
				time.Sleep(10 * time.Millisecond)
				return budgetResponse(`<rss><channel><item><title>Dune.2021.1080p.BluRay.x264</title>
					<guid>quick</guid><link>http://127.0.0.1:18001/nzb/quick</link></item></channel></rss>`), nil
			default:
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
		})
		req := budgetReq
		req.AlternativeTitles = []string{"Dune Part One"}
		results, err := c.SearchRescue(ctx, req)
		if err != nil || len(results) == 0 || !coverage.Incomplete() {
			t.Fatalf("partial rescue got %v, %v, incomplete=%t", results, err, coverage.Incomplete())
		}
		var completed, canceled bool
		queries, _ := log.Queries()
		for _, q := range queries {
			completed = completed || q.Rescue && q.Duration > 0 && q.Results > 0
			canceled = canceled || q.Rescue && q.Duration > 0 && q.Err != ""
		}
		if !completed || !canceled {
			t.Fatalf("expected timed entries for successful and canceled queries: %+v", queries)
		}
	})
}

// delayedBudgetDeadline exposes the governing deadline while its cancellation
// is still pending, as can happen when the context timer callback is delayed.
type delayedBudgetDeadline struct {
	context.Context
	deadline time.Time
}

func (ctx delayedBudgetDeadline) Deadline() (time.Time, bool) { return ctx.deadline, true }

func TestSearchBudgetExpiringDuringCapsCountsOnce(t *testing.T) {
	for _, entry := range []struct {
		name string
		run  func(*Client, context.Context, core.SearchRequest) ([]core.Release, error)
	}{
		{"search", (*Client).Search},
		{"rescue", (*Client).SearchRescue},
	} {
		t.Run(entry.name, func(t *testing.T) {
			t.Run("indexer deadline", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					c := budgetClient(time.Second, func(r *http.Request) (*http.Response, error) {
						if r.URL.Query().Get("t") != "caps" {
							t.Fatal("unexpected query after stalled caps")
						}
						<-r.Context().Done()
						// A transport can report cancellation even though the
						// governing context expired with a deadline.
						return nil, context.Canceled
					})
					assertCapsBudgetFailure(t, c, t.Context(), entry.run)
				})
			})
			t.Run("delayed deadline callback", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const budget = 2 * time.Second
					parent, cancel := context.WithTimeoutCause(t.Context(), budget+time.Second, errSearchCeiling)
					defer cancel()
					ctx := delayedBudgetDeadline{parent, time.Now().Add(budget - time.Millisecond)}
					var legacyCanceled atomic.Bool
					c := budgetClient(budget, func(r *http.Request) (*http.Response, error) {
						select {
						case <-r.Cancel: //nolint:staticcheck // Exercise net/http's legacy timer for a wrapped transport.
							legacyCanceled.Store(true)
							return nil, errors.New("net/http: request canceled")
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
					})
					var afterLegacyCancel atomic.Int32
					c.now = func() time.Time {
						// Let Caps record its failed fetch while ctx is still
						// live. Deliver the deadline as the next query starts.
						if legacyCanceled.Load() && afterLegacyCancel.Add(1) > 1 {
							<-ctx.Done()
						}
						return time.Now()
					}
					assertCapsBudgetFailure(t, c, ctx, entry.run)
				})
			})
		})
	}
}

func assertCapsBudgetFailure(t *testing.T, c *Client, ctx context.Context, run func(*Client, context.Context, core.SearchRequest) ([]core.Release, error)) {
	t.Helper()
	if _, err := run(c, ctx, budgetReq); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("search error = %v, want caps budget deadline", err)
	}
	if got := breakerFailures(c); got != 1 {
		t.Fatalf("breaker failures = %d, want 1 for a budget that expired during caps", got)
	}
}

func TestSearchCallerCancelDuringCapsStaysNeutral(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c := budgetClient(10*time.Second, func(r *http.Request) (*http.Response, error) {
			cancel()
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		if _, err := c.Search(ctx, budgetReq); !errors.Is(err, context.Canceled) {
			t.Fatalf("search error = %v, want caller cancellation", err)
		}
		if got := breakerFailures(c); got != 0 {
			t.Fatalf("breaker failures = %d, want 0 for a caller leaving during caps", got)
		}
	})
}

func TestBackgroundCeilingBeatsLongerIndexerBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fallbacks atomic.Int32
		m := NewManager(nil, []config.Indexer{budgetIndexer()}, Options{RequestTimeout: 10 * time.Second})
		defer m.Close()
		m.Clients()[0].guarded.Transport = budgetFallback(func() { fallbacks.Add(1) }, 0)
		const ceiling = 3 * time.Second
		started := time.Now()
		res, _ := m.SearchWithOptions(t.Context(), budgetReq, core.IndexerSearchOptions{
			BackgroundTimeout: ceiling,
			WaitTimeout:       5 * time.Second,
		})
		if elapsed := time.Since(started); elapsed != ceiling {
			t.Fatalf("search ran %s, want the %s manager ceiling", elapsed, ceiling)
		}
		st := statusByID(res.Indexers)["budget"]
		if st.Status != core.IndexerStatusTimedOut || fallbacks.Load() == 0 {
			t.Fatalf("status = %q, fallbacks = %d, want timed out after a stalled fallback", st.Status, fallbacks.Load())
		}
	})
}
