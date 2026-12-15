package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// pacedTransport answers caps at once and searches after delay(n), where n
// counts search requests so far. It records when each request arrived.
type pacedTransport struct {
	mu       sync.Mutex
	searches int
	at       []time.Time
	delay    func(n int) time.Duration
}

func (p *pacedTransport) roundTrip(r *http.Request) (*http.Response, error) {
	p.mu.Lock()
	p.at = append(p.at, time.Now())
	n := p.searches
	if r.URL.Query().Get("t") != "caps" {
		p.searches++
	}
	p.mu.Unlock()
	if r.URL.Query().Get("t") == "caps" {
		return budgetResponse(budgetCaps), nil
	}
	select {
	case <-time.After(p.delay(n)):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	return budgetResponse(pacedResult), nil
}

// pacedResult is one release, so a search needs no fallback queries.
const pacedResult = `<rss><channel><item><title>Dune.2021.1080p.WEB-DL.x264-GRP</title><guid>dune-1</guid>` +
	`<link>http://127.0.0.1:18001/nzb?id=dune-1</link><enclosure url="http://127.0.0.1:18001/nzb?id=dune-1" length="8000000000" type="application/x-nzb"/>` +
	`</item></channel></rss>`

// maxPerMinute is the most requests in any 60-second window.
func (p *pacedTransport) maxPerMinute() int {
	p.mu.Lock()
	ts := slices.Clone(p.at)
	p.mu.Unlock()
	slices.SortFunc(ts, func(a, b time.Time) int { return a.Compare(b) })
	best, j := 0, 0
	for i := range ts {
		for ts[i].Sub(ts[j]) >= time.Minute {
			j++
		}
		best = max(best, i-j+1)
	}
	return best
}

func pacedClient(rpm int, tr *pacedTransport) *Client {
	cfg := budgetIndexer()
	c := New(cfg, nil, Options{})
	c.hosts.pacer(hostKey(cfg.URL)).noteHeader(time.Minute/time.Duration(rpm), paceQuietPeriod)
	c.guarded.Transport = roundTripFunc(tr.roundTrip)
	return c
}

func pacedReq(i int) core.SearchRequest {
	return core.SearchRequest{Title: "Dune", IDs: core.IDs{IMDB: fmt.Sprintf("tt%07d", 1_000_000+i)}, Type: core.MediaMovie, Year: 2021}
}

// Exercise pacing after admission, without asking a public title search to
// spend a request from an unattended context.
func pacedSearchRequest(ctx context.Context, c *Client, i int) ([]core.Release, error) {
	req := pacedReq(i)
	return c.requestSearch(ctx, url.Values{"t": {"movie"}, "imdbid": {req.IDs.IMDB}}, c.searchIdentityFor(req), config.IdentityMediaTypeForSearch(req))
}

// TestPacedBackgroundLoadNeverTripsBreaker runs 24 background searchers
// against a 60 RPM indexer whose answers slow from 1s to 7s once the
// breaker has an adaptive latency profile (10s timeout floor). A pacer wait
// must never eat into a request's timeout: no request may be cut off and
// counted against the indexer, and no searcher may see it paused.
func TestPacedBackgroundLoadNeverTripsBreaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := &pacedTransport{delay: func(n int) time.Duration {
			if n < 12 {
				return time.Second
			}
			return 7 * time.Second
		}}
		c := pacedClient(60, tr)
		ctx, cancel := context.WithTimeout(core.WithBackgroundAnalysis(t.Context()), 4*time.Minute)
		defer cancel()
		var next, ok, busy, paused, failed atomic.Int32
		var wg sync.WaitGroup
		for range 24 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for ctx.Err() == nil {
					_, err := pacedSearchRequest(ctx, c, int(next.Add(1)))
					switch {
					case err == nil:
						ok.Add(1)
					case errors.Is(err, ErrIndexerPaused):
						paused.Add(1)
						return
					case errors.Is(err, core.ErrIndexerHostBusy):
						busy.Add(1)
						time.Sleep(time.Second)
					case ctx.Err() != nil:
					default:
						failed.Add(1)
						t.Errorf("search failed: %v", err)
						return
					}
				}
			}()
		}
		wg.Wait()
		c.backgroundBR.mu.Lock()
		failures, open := c.backgroundBR.failures, !c.backgroundBR.openUntil.IsZero()
		c.backgroundBR.mu.Unlock()
		t.Logf("ok=%d busy=%d paused=%d failed=%d max/min=%d breaker failures=%d open=%v", ok.Load(), busy.Load(), paused.Load(), failed.Load(), tr.maxPerMinute(), failures, open)
		if paused.Load() > 0 || failed.Load() > 0 || open {
			t.Fatalf("pacing tripped the breaker: paused=%d failed=%d open=%v", paused.Load(), failed.Load(), open)
		}
		if got := tr.maxPerMinute(); got > 60 {
			t.Fatalf("%d requests in one minute, limit 60", got)
		}
		// The host gate admits one background request per indexer, so
		// 7s answers bound throughput near 4min/7s searches.
		if ok.Load() < 30 {
			t.Fatalf("only %d searches completed in 4 minutes at 60 RPM", ok.Load())
		}
	})
}

// TestSearchTakesOnePacerTurnPerRequest checks that a search request is
// paced once, not again when the HTTP call re-enters the host slot its
// guard already holds.
func TestSearchTakesOnePacerTurnPerRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := &pacedTransport{delay: func(int) time.Duration { return 0 }}
		c := pacedClient(60, tr)
		ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
		ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
		defer cancel()
		const n = 5
		for i := range n {
			if _, err := c.Search(ctx, pacedReq(i)); err != nil {
				t.Fatal(err)
			}
		}

	})
}

// TestPacerForegroundGoesFirst checks that a playback request waits one
// interval behind a full background queue, not behind the queue.
func TestPacerForegroundGoesFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p pacer
		p.noteHeader(time.Second, paceQuietPeriod)
		bg := core.WithBackgroundAnalysis(t.Context())
		if err := p.wait(bg, paceSearch, 0); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 5 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := p.wait(bg, paceSearch, 0); err != nil {
					t.Error(err)
				}
			}()
		}
		synctest.Wait()
		p.mu.Lock()
		searches := len(p.queue[paceSearch])
		p.mu.Unlock()
		if err := p.wait(t.Context(), paceForeground, 0); err != nil {
			t.Fatal(err)
		}
		if err := p.wait(withPaceGrab(bg), paceGrab, 0); err != nil {
			t.Fatal(err)
		}
		p.mu.Lock()
		stillQueued := len(p.queue[paceSearch])
		p.mu.Unlock()
		if searches == 0 || stillQueued != searches {
			t.Fatal("queued searches departed ahead of foreground work or a grab")
		}
		wg.Wait()
	})
}

// TestPacerBackgroundRefusalCarriesRetryHint checks the fail-fast refusal
// for a background request whose turn lies beyond the wait bound.
func TestPacerBackgroundRefusalCarriesRetryHint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p pacer
		p.noteHeader(time.Second, paceQuietPeriod)
		bg := core.WithBackgroundAnalysis(t.Context())
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		// One departure now, then the queue fills to the 8s bound.
		for i := 0; i <= int(maxBackgroundPaceWait/time.Second); i++ {
			go func() { _ = p.wait(ctx, paceSearch, 0) }()
		}
		synctest.Wait()
		err := p.wait(bg, paceSearch, 0)
		hint, ok := PacedRetryAfter(err)
		if !errors.Is(err, core.ErrIndexerHostBusy) || !ok || hint < time.Second {
			t.Fatalf("err = %v hint = %s ok = %v", err, hint, ok)
		}
		// Waiters that leave give their turns back: the queue does not drift.
		cancel()
		synctest.Wait()
		if err := p.wait(bg, paceSearch, 0); err != nil {
			t.Fatal(err)
		}

	})
}

// TestBackgroundBudgetRefusedBeforePacerWait checks that a background
// search the daily background ceiling refuses is refused at once, not after
// waiting for a pacer turn it then wastes.
func TestBackgroundBudgetRefusedBeforePacerWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := &pacedTransport{delay: func(int) time.Duration { return 0 }}
		c := pacedClient(600, tr)
		cfg := c.Config()
		cfg.DailyLimit = 10 // background ceiling: 8
		c.UpdateConfig(cfg)
		bg := core.WithBackgroundAnalysis(t.Context())
		var i int
		for ; i < 20; i++ {
			if _, err := pacedSearchRequest(bg, c, i); err != nil {
				break
			}
		}
		if i == 0 || i >= 20 {
			t.Fatalf("background ceiling never reached after %d searches", i)
		}
		p := c.hosts.pacer(hostKey(c.Config().URL))
		p.noteHeader(time.Minute, paceQuietPeriod)
		_, err := pacedSearchRequest(bg, c, 100)
		if !errors.Is(err, errSpeculativeShare) {
			t.Fatalf("err = %v, want a background share refusal before pacing", err)
		}
	})
}

// TestForegroundBehindBackgroundQueueNeverTripsBreaker sends playback
// searches while 24 background searchers keep the pacer queue full. A
// playback search must go ahead of the queue, and its wait must never be
// cut off by the adaptive timeout and counted against the indexer, which
// would pause it for everyone.
func TestForegroundBehindBackgroundQueueNeverTripsBreaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := &pacedTransport{delay: func(int) time.Duration { return 500 * time.Millisecond }}
		c := pacedClient(60, tr)
		play := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
		// An adaptive latency profile (10s timeout floor).
		for i := range 12 {
			if _, err := c.Search(play, pacedReq(i)); err != nil {
				t.Fatal(err)
			}
		}
		bg, cancel := context.WithCancel(core.WithBackgroundAnalysis(t.Context()))
		var next atomic.Int32
		next.Store(1000)
		var wg sync.WaitGroup
		for range 24 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for bg.Err() == nil {
					_, err := pacedSearchRequest(bg, c, int(next.Add(1)))
					switch {
					case err == nil:
					case errors.Is(err, core.ErrIndexerHostBusy):
						time.Sleep(time.Second)
					case bg.Err() != nil:
						return
					default:
						t.Errorf("background request failed: %v", err)
						return
					}
				}
			}()
		}
		time.Sleep(30 * time.Second)
		for i := range 6 {
			_, err := c.Search(play, pacedReq(500+i))
			if err != nil {
				t.Errorf("playback search %d: %v", i, err)
			}
			time.Sleep(5 * time.Second)
		}
		cancel()
		wg.Wait()
		c.br.mu.Lock()
		failures, open := c.br.failures, !c.br.openUntil.IsZero()
		c.br.mu.Unlock()
		if failures > 0 || open {
			t.Fatalf("playback: breaker failures %d, open %v", failures, open)
		}
	})
}
