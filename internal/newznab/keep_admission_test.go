package newznab

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestKeepDailyShare(t *testing.T) {
	for _, mode := range []string{"memory", "database", "unlimited"} {
		t.Run(mode, func(t *testing.T) {
			cfg := testConfig("https://index.invalid")
			cfg.DailyLimit = 10
			cfg.UnlimitedDailyLimit = mode == "unlimited"
			clock := &fakeClock{t: time.Unix(1800000000, 0)}
			opts := Options{Now: clock.now}
			c := New(cfg, nil, opts)
			if mode == "database" {
				c = New(cfg, store.OpenTest(t), opts)
			}
			keep := core.WithKeptBackground(t.Context())
			play := core.WithExplicitPlay(t.Context())
			for range 2 {
				if err := c.reserve(play, "hit"); err != nil {
					t.Fatal(err)
				}
			}
			for range 5 {
				if err := c.reserve(keep, "hit"); err != nil {
					t.Fatal(err)
				}
			}
			if c.db != nil {
				c = New(cfg, c.db, opts)
			}
			err := c.reserve(keep, "hit")
			if mode == "unlimited" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, core.ErrBudgetExhausted) {
				t.Error("exceeded half", err)
			}
			for range 3 {
				if err := c.reserve(play, "hit"); err != nil {
					t.Fatal("viewer share lost", err)
				}
			}
			clock.add(24 * time.Hour)
			if err := c.reserve(keep, "hit"); err != nil {
				t.Fatal("next day", err)
			}
		})
	}
}

func TestKeepEmptyCascade(t *testing.T) {
	for _, req := range []core.SearchRequest{
		{Type: core.TypeMovie, Title: "Nothing Here", Year: 2020, IDs: core.IDs{IMDB: "tt7654321", TMDB: 999}},
		{Type: core.TypeEpisode, Title: "Nothing Show", Season: 2, Episode: 3, IDs: core.IDs{TVDB: 4242, IMDB: "tt1111111"}},
	} {
		t.Run(req.Title, func(t *testing.T) {
			clock := &fakeClock{t: time.Unix(1800000000, 0)}
			var hits atomic.Int64
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body := `<rss version="2.0"><channel></channel></rss>`
				if r.URL.Query().Get("t") == "caps" {
					body = loadFixture(t, "caps.xml", "https://index.invalid")
				} else {
					hits.Add(1)
				}
				return &http.Response{Request: r, Header: http.Header{}, StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			cfg := testConfig("https://index.invalid")
			cfg.UnlimitedDailyLimit = true
			c := New(cfg, nil, Options{Now: clock.now, UnguardedTransportForTests: rt})
			search := func(ctx context.Context, send bool) {
				t.Helper()
				before := hits.Load()
				rows, err := c.Search(ctx, req)
				if err != nil || len(rows) != 0 || (hits.Load() > before) != send {
					t.Errorf("sent=%v want %v rows=%v err=%v", hits.Load() > before, send, rows, err)
				}
			}
			keep := core.WithIndexerPurpose(core.WithKeptBackground(t.Context()), core.IndexerPurposeKeep)
			search(keep, true)
			clock.add(30 * time.Minute)
			search(keep, false)
			search(core.WithExplicitPlay(t.Context()), true)
			clock.add(6 * time.Hour)
			search(keep, true)
		})
	}
}

// A virtual timer can wake the worker after synctest.Wait. Read each
// admission counter under the same lock used by the request.
func hasKeepAdmission(c *Client) bool {
	c.hosts.mu.Lock()
	hosts := len(c.hosts.hosts)
	c.hosts.mu.Unlock()
	c.backgroundBR.mu.Lock()
	flights := c.backgroundBR.inFlight
	c.backgroundBR.mu.Unlock()
	c.budgetMu.Lock()
	pending := c.mem.pendingHits
	c.budgetMu.Unlock()
	return hosts != 0 || flights != 0 || pending != 0
}

func TestKeepWaitsWithoutReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig("https://proxy.invalid/1")
		var sent atomic.Bool
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sent.Store(true)
			time.Sleep(time.Second)
			return &http.Response{Request: r, Header: http.Header{}, StatusCode: 200, Body: io.NopCloser(strings.NewReader("<rss><channel/></rss>"))}, nil
		})
		c := New(cfg, nil, Options{UnguardedTransportForTests: rt})
		p := c.hosts.pacer(c.paceKey(cfg.URL))
		p.interval, p.learnedAt, p.last = 6*time.Second, time.Now(), time.Now()
		keep := core.WithKeptBackground(t.Context())
		done := make(chan error, 1)
		go func() {
			rows, err := pacedSearchRequest(keep, c, 1)
			if len(rows) != 0 {
				t.Error(rows)
			}
			done <- err
		}()
		synctest.Wait()
		if sent.Load() || hasKeepAdmission(c) {
			t.Error("held host, breaker or lease during pacing")
		}
		play, err := c.hosts.Acquire(core.WithExplicitPlay(t.Context()), cfg.URL, "play")
		if err != nil {
			t.Fatal(err)
		}
		play()
		if err := <-done; err != nil || !sent.Load() {
			t.Fatal("failed after turn", err)
		}
		if c.backgroundBR.n == 0 || c.backgroundBR.samples[0] >= 6*time.Second {
			t.Error("pacing included in latency", c.backgroundBR.samples[0])
		}
	})
}

func TestKeepBackendDeparture(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig("https://index.invalid")
		cfg.Kind = "stremio"
		cfg.DailyLimit = 20
		c := New(cfg, nil, Options{})
		keep := core.WithKeptBackground(t.Context())
		p := c.hosts.pacer(c.paceKey(cfg.URL))
		p.interval, p.learnedAt = time.Second, time.Now()
		done := make(chan error, 1)
		go func() {
			_, err := c.stampBackend(keep, "search", false, func(ctx context.Context, reserve func(context.Context, string) error) ([]core.Release, error) {
				for range 2 {
					if err := reserve(ctx, "hit"); err != nil {
						return nil, err
					}
				}
				return nil, nil
			})
			done <- err
		}()
		synctest.Wait()
		if hasKeepAdmission(c) {
			t.Error("backend held admission between departures")
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if c.mem.hits != 2 || c.mem.pendingHits != 0 || p.last.IsZero() {
			t.Error("unsettled backend requests", c.mem)
		}
	})
}
