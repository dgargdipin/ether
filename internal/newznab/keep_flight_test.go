package newznab

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func TestKeepSearchDoesNotDelayPlay(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			g := searchFlights{followAdmitted: true}
			gate := make(chan struct{})
			keep := core.WithKeepAdd(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole))
			go func() {
				g.run(keep, "query", nil, func(ctx context.Context) ([]core.Release, error) {
					// The first request was admitted but its fallback still needs a turn.
					if fallback {
						noteSearchAdmitted(ctx)
					}
					<-gate
					return nil, core.ErrBudgetExhausted
				})
			}()
			synctest.Wait()
			ran := false
			go func() {
				g.run(core.WithExplicitPlay(t.Context()), "query", nil, func(context.Context) ([]core.Release, error) { ran = true; return nil, nil })
			}()
			synctest.Wait()
			if !ran {
				t.Errorf("Play waited for keep search, fallback=%v", fallback)
			}
			close(gate)
		})
	}
}

type queuedKeepVault struct {
	testVault
	gate chan struct{}
}

func (v *queuedKeepVault) ByAlias(ctx context.Context, source, id string) (vault.Key, bool, error) {
	if core.KeepAdd(ctx) {
		<-v.gate
	}
	return v.testVault.ByAlias(ctx, source, id)
}

func TestKeepGrabYieldsToPlay(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		v := &queuedKeepVault{gate: make(chan struct{})}
		r := core.Release{ID: "release", IndexerID: "idx1"}
		if _, err := v.Put(t.Context(), vault.PutRequest{Release: r, NZB: []byte("<nzb/>")}); err != nil {
			t.Fatal(err)
		}
		c := New(testConfig(""), nil, Options{Vault: v})
		f, _ := c.joinNZBFlight(core.WithKeepAdd(t.Context()), r.ID, r)
		// Model a grab between the first connection and its fallback turn.
		f.sent.Store(fallback)
		play, started := c.joinNZBFlight(core.WithExplicitPlay(t.Context()), r.ID, r)
		close(v.gate)
		<-f.done
		<-play.done
		if !started || play == f || play.err != nil || !play.cached {
			t.Errorf("Play grab fallback=%v started=%v err=%v", fallback, started, play.err)
		}
	}
}

func TestKeepHostSlots(t *testing.T) {
	const url = "https://indexer.example/search"
	for _, ctx := range []context.Context{core.WithKeepAdd(t.Context()), withPaceGrab(core.WithKeepAdd(t.Context())), core.WithKeptBackground(t.Context())} {
		for _, limit := range []int{1, 2} {
			l := NewHostLimiter(limit)
			if limit > 1 {
				release, err := l.Acquire(ctx, url, "first")
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			release, err := l.Acquire(ctx, url, "second")
			if release != nil {
				release()
			}
			if !errors.Is(err, core.ErrIndexerHostBusy) {
				t.Errorf("limit %d: last slot available to Keep: %v", limit, err)
			}
			play, err := l.Acquire(core.WithExplicitPlay(ctx), url, "second")
			if err != nil {
				t.Fatal(err)
			}
			play()
		}
	}
}

func TestKeepGrabSessions(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL session locks")
	}
	c := New(testConfig(""), db, Options{Vault: &testVault{}})
	ctx := core.WithKeepAdd(t.Context())
	for _, id := range []string{"a", "b", "c"} {
		unlock, err := c.lockNZBGrab(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
	}
	unlock, err := c.lockNZBGrab(ctx, "d")
	if unlock != nil {
		unlock()
	}
	if !errors.Is(err, core.ErrIndexerHostBusy) {
		t.Errorf("last session available to Keep: %v", err)
	}
	play, err := c.lockNZBGrab(core.WithExplicitPlay(ctx), "e")
	if err != nil {
		t.Fatal(err)
	}
	play()
}

func TestKeepBreaker(t *testing.T) {
	c := New(testConfig(""), nil, Options{})
	ctx := core.WithKeepAdd(t.Context())
	for range backgroundBreakerThreshold {
		_, err := c.guardSearch(ctx, "", false, 0, func(context.Context) ([]core.Release, error) { return nil, core.ErrSourceUnavailable })
		if !errors.Is(err, core.ErrSourceUnavailable) {
			t.Fatal(err)
		}
	}
	if !errors.Is(c.searchPaused(ctx), ErrIndexerPaused) || c.searchPaused(core.WithExplicitPlay(ctx)) != nil || c.br.failures != 0 {
		t.Error("Keep failures escaped the background breaker")
	}
}

func TestKeepCapsFailure(t *testing.T) {
	for _, mark := range []func(context.Context) context.Context{core.WithKeepAdd, core.WithKeptBackground} {
		var healthy atomic.Bool
		caps := loadFixture(t, "caps.xml", "")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !healthy.Load() {
				http.Error(w, "unavailable", http.StatusInternalServerError)
				return
			}
			w.Write([]byte(caps))
		}))
		t.Cleanup(srv.Close)
		c := New(testConfig(srv.URL), nil, Options{})
		ctx := mark(t.Context())
		if _, err := c.Caps(ctx); err == nil {
			t.Fatal("expected failed Keep fetch")
		}
		healthy.Store(true)
		if _, err := c.Caps(ctx); !errors.Is(err, errCapsUnavailable) {
			t.Fatal("Keep lost its own backoff", err)
		}
		if got, err := c.Caps(core.WithExplicitPlay(ctx)); err != nil || got == nil {
			t.Errorf("Play refresh suppressed: %v", err)
		}
	}
}

func TestKeepSearchBudget(t *testing.T) {
	cfg := budgetIndexer()
	cfg.DailyLimit = 2
	c := New(cfg, nil, Options{})
	ctx := core.WithKeptBackground(t.Context())
	for _, work := range []context.Context{ctx, core.WithSpeculativeGrabs(ctx)} {
		if grabPermitted(work) {
			t.Error("kept background got a grab")
		}
		if err := c.reserve(work, "hit"); !errors.Is(err, core.ErrBudgetExhausted) {
			t.Error("spent playback reserve", err)
		}
		if paceClassFor(work) != paceSearch || paceClassFor(withPaceGrab(work)) != paceGrab {
			t.Error("wrong pace class")
		}
	}
	play := core.WithExplicitPlay(ctx)
	if err := c.reserve(play, "hit"); err != nil || !grabPermitted(play) || paceClassFor(play) != paceForeground {
		t.Error("explicit Play lost priority", err)
	}
}

func TestKeepSerialSearch(t *testing.T) {
	for _, rescue := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			c := New(budgetIndexer(), nil, Options{})
			c.hosts = NewHostLimiter(-1)
			gate := make(chan struct{})
			var blocked atomic.Int32
			var primary atomic.Bool
			c.guarded.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Query().Get("t") == "caps" {
					return budgetResponse(budgetCaps), nil
				}
				if rescue || primary.Swap(true) {
					blocked.Add(1)
					<-gate
				}
				return budgetResponse("<rss><channel></channel></rss>"), nil
			})
			go func() {
				req := pacedReq(1)
				if rescue {
					req.Type = core.TypeEpisode
					req.Season = 1
					req.Episode = 24
				}
				req.OriginalTitle = "Other"
				req.AlternativeTitles = []string{"Another", "More"}
				ctx := core.WithKeepAdd(t.Context())
				var err error
				if rescue {
					_, err = c.SearchRescue(ctx, req)
				} else {
					_, err = c.Search(ctx, req)
				}
				if err != nil {
					t.Error(err)
				}
			}()
			synctest.Wait()
			if n := blocked.Load(); n != 1 {
				t.Errorf("rescue=%t: concurrent attempts %d", rescue, n)
			}
			close(gate)
			synctest.Wait()
		})
	}
}

// No refused search can consume a departure, even when the atomic
// budget check discovers a refusal after a successful preflight.
func TestKeepPacedRefusal(t *testing.T) {
	for _, site := range []string{"newznab", "torznab", "prowlarr", "zilean", "stremio", "cardigann", "addon"} {
		for _, phase := range []string{"ceiling", "reservation"} {
			t.Run(site+"/"+phase, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					cfg := budgetIndexer()
					if phase == "ceiling" {
						cfg.DailyLimit = 2
					}
					switch site {
					case "torznab":
						cfg.Protocol = "torrent"
					case "stremio", "cardigann", "addon", "zilean":
						cfg.Kind = site
					}
					opts := Options{}
					if site == "prowlarr" {
						opts.ProwlarrURL = cfg.URL
					}
					c := New(cfg, nil, opts)
					key := c.paceKey(cfg.URL)
					p := c.hosts.pacer(key)
					p.noteHeader(time.Minute, paceQuietPeriod)
					ctx := core.WithKeptBackground(t.Context())
					ctx = core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return core.ErrBudgetExhausted })
					var err error
					if cfg.UsesBackend() {
						_, err = c.stampBackend(ctx, "search", false, func(ctx context.Context, reserve func(context.Context, string) error) ([]core.Release, error) {
							return nil, reserve(ctx, "hit")
						})
					} else {
						_, err = pacedSearchRequest(ctx, c, 1)
					}
					if !errors.Is(err, core.ErrBudgetExhausted) {
						t.Fatal(err)
					}
					before := time.Now()
					if err = c.waitForPacer(core.WithExplicitPlay(t.Context()), key); err != nil || !time.Now().Equal(before) {
						t.Fatal("refused hit delayed Play", time.Since(before), err)
					}
				})
			})
		}
	}
}

func TestKeepProvisionalDeparture(t *testing.T) {
	for _, sent := range []bool{false, true} {
		db := store.OpenTest(t)
		cfg := budgetIndexer()
		cfg.DailyLimit = 10
		c := New(cfg, db, Options{})
		ctx, cancel := context.WithCancel(core.WithKeptBackground(t.Context()))
		var hit PendingHit
		if err := c.reserve(hit.Context(ctx), "hit"); err != nil {
			cancel()
			t.Fatal(err)
		}
		cancel()
		hit.Sent = sent
		if err := hit.Settle(); err != nil {
			t.Fatal(err)
		}
		usage, err := c.Remaining(t.Context())
		if err != nil || (usage.HitsUsed > 0) != sent {
			t.Fatalf("sent=%v usage=%v err=%v", sent, usage, err)
		}
	}
}
