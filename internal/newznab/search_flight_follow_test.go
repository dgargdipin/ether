package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func detailCtx(ctx context.Context) context.Context {
	return core.WithIndexerPurpose(ctx, core.IndexerPurposeDetail)
}

func playCtx(ctx context.Context) (context.Context, *core.SourceRequests) {
	return core.WithSourceRequests(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback))
}

// Play follows a background request for the same query once the indexer
// admitted it, and sends nothing itself. Before admission, and when the
// followed request fails or misses part of its answer, Play sends its own.
func TestPlayFollowsAdmittedBackgroundQuery(t *testing.T) {
	for _, tc := range []struct {
		name       string
		follow     bool // followAdmitted set on the flights
		admit      bool
		err        error
		incomplete bool
		wantOwn    bool
	}{
		{name: "admitted", follow: true, admit: true},
		{name: "not admitted", follow: true, wantOwn: true},
		{name: "failed", follow: true, admit: true, err: errors.New("indexer error"), wantOwn: true},
		{name: "cancelled", follow: true, admit: true, err: context.Canceled, wantOwn: true},
		{name: "incomplete", follow: true, admit: true, incomplete: true, wantOwn: true},
		{name: "title flights", admit: true, wantOwn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := searchFlights{followAdmitted: tc.follow}
				started, release := make(chan struct{}), make(chan struct{})
				bgDone := make(chan struct{})
				go func() {
					defer close(bgDone)
					_, _ = g.run(detailCtx(t.Context()), "k", nil, func(ctx context.Context) ([]core.Release, error) {
						if tc.admit {
							noteSearchAdmitted(ctx)
						}
						close(started)
						<-release
						if tc.incomplete {
							core.NoteSearchIncomplete(ctx)
						}
						return []core.Release{{ID: "background"}}, tc.err
					})
				}()
				<-started
				ctx, joins := playCtx(t.Context())
				ctx, coverage := core.WithSearchCoverage(ctx)
				var own atomic.Int32
				var arrived []core.Release
				got := make(chan []core.Release, 1)
				go func() {
					out, err := g.run(ctx, "k", func(rs []core.Release) { arrived = append(arrived, rs...) }, func(context.Context) ([]core.Release, error) {
						own.Add(1)
						return []core.Release{{ID: "own"}}, nil
					})
					if err != nil {
						t.Errorf("play search: %v", err)
					}
					got <- out
				}()
				synctest.Wait()
				if !tc.wantOwn && own.Load() != 0 {
					t.Fatal("Play sent its own request alongside an admitted background one")
				}
				close(release)
				<-bgDone
				out := <-got
				want := "background"
				if tc.wantOwn {
					want = "own"
				}
				if len(out) != 1 || out[0].ID != want {
					t.Fatalf("Play got %v, want %s", out, want)
				}
				wantRequests, wantJoins := int32(0), int64(1)
				if tc.wantOwn {
					wantRequests, wantJoins = 1, 0
				}
				if own.Load() != wantRequests || joins.Joined() != wantJoins {
					t.Fatalf("Play sent %d requests and joined %d, want %d and %d", own.Load(), joins.Joined(), wantRequests, wantJoins)
				}
				if coverage.Incomplete() {
					t.Fatal("Play's search was marked incomplete")
				}
				if !tc.wantOwn && (len(arrived) != 1 || arrived[0].ID != "background") {
					t.Fatalf("arrivals = %v", arrived)
				}
			})
		})
	}
}

// Background work still follows a running Play request.
func TestBackgroundStillFollowsPlayQuery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := searchFlights{followAdmitted: true}
		started, release := make(chan struct{}), make(chan struct{})
		playDone := make(chan struct{})
		pctx, _ := playCtx(t.Context())
		go func() {
			defer close(playDone)
			_, _ = g.run(pctx, "k", nil, func(ctx context.Context) ([]core.Release, error) {
				noteSearchAdmitted(ctx)
				close(started)
				<-release
				return []core.Release{{ID: "play"}}, nil
			})
		}()
		<-started
		var own atomic.Int32
		got := make(chan []core.Release, 1)
		go func() {
			out, _ := g.run(detailCtx(t.Context()), "k", nil, func(context.Context) ([]core.Release, error) {
				own.Add(1)
				return []core.Release{{ID: "own"}}, nil
			})
			got <- out
		}()
		synctest.Wait()
		close(release)
		<-playDone
		if out := <-got; len(out) != 1 || out[0].ID != "play" || own.Load() != 0 {
			t.Fatalf("background got %v with %d own requests", out, own.Load())
		}
	})
}

// Many Play searches following one admitted background request, while
// others start, stay race-free and each get one answer.
func TestPlayFollowsAdmittedBackgroundQueryConcurrently(t *testing.T) {
	g := searchFlights{followAdmitted: true}
	admitted, release := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = g.run(detailCtx(t.Context()), "k", nil, func(ctx context.Context) ([]core.Release, error) {
			noteSearchAdmitted(ctx)
			close(admitted)
			<-release
			return []core.Release{{ID: "background"}}, nil
		})
	}()
	<-admitted
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, _ := playCtx(t.Context())
			out, err := g.run(ctx, "k", nil, func(context.Context) ([]core.Release, error) {
				return []core.Release{{ID: "own"}}, nil
			})
			if err != nil || len(out) != 1 {
				t.Errorf("play got %v, %v", out, err)
			}
		}()
	}
	close(release)
	wg.Wait()
}

// End to end through one client: Play's fresh search follows the detail
// page's fresh request already on the wire, so the indexer sees one request.
func TestPlayFollowsDetailRequestOnTheWire(t *testing.T) {
	forgetPrivate(t)
	var hits atomic.Int32
	first := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(newznabSearchHandler(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(first)
			<-release
		}
		fmt.Fprint(w, rssEnvelope(torrentItem("Film.2024.1080p.WEB-DL-GRP", "s", "0123456789abcdef0123456789abcdef01234567", false)))
	}))
	defer srv.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	cfg := testConfig(srv.URL)
	cfg.Protocol = "torrent"
	c := New(cfg, nil, Options{})
	req := core.SearchRequest{Type: core.TypeMovie, Title: "Film", Year: 2024, Fresh: true}

	bgDone := make(chan error, 1)
	go func() {
		_, err := c.Search(detailCtx(t.Context()), req)
		bgDone <- err
	}()
	select {
	case <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("detail request did not reach the indexer")
	}
	ctx, joins := playCtx(t.Context())
	playDone := make(chan []core.Release, 1)
	go func() {
		rs, err := c.Search(ctx, req)
		if err != nil {
			t.Errorf("play search: %v", err)
		}
		playDone <- rs
	}()
	// Play reaches the running request well within this; had it sent its
	// own, the indexer would already have answered it.
	time.Sleep(300 * time.Millisecond)
	close(release)
	if err := <-bgDone; err != nil {
		t.Fatalf("detail search: %v", err)
	}
	if rs := <-playDone; len(rs) != 1 {
		t.Fatalf("play got %d releases", len(rs))
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("indexer saw %d search requests, want 1", n)
	}
	if joins.Joined() != 1 {
		t.Fatalf("joins = %d, want 1", joins.Joined())
	}
}

// runBackground runs one background request through g to completion.
func runBackground(t *testing.T, g *searchFlights, admit bool, err error, incomplete, partial bool) {
	t.Helper()
	_, _ = g.run(detailCtx(t.Context()), "k", nil, func(ctx context.Context) ([]core.Release, error) {
		if admit {
			noteSearchAdmitted(ctx)
		}
		if incomplete {
			core.NoteSearchIncomplete(ctx)
		}
		if partial {
			core.NoteSourcePartial(ctx)
		}
		return []core.Release{{ID: "background"}}, err
	})
}

// Play reuses, at once, the whole answer a background request for the same
// query completed within recentAnswerWindow. A failed, partial or
// incomplete answer, one served without a request (from a cache), an older
// one, or a search that must ask itself (OwnSourceRequests) is not reused.
func TestPlayReusesRecentBackgroundAnswer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		admit      bool
		err        error
		incomplete bool
		partial    bool
		age        time.Duration
		own        bool // OwnSourceRequests
		wantReuse  bool
	}{
		{name: "fresh", admit: true, wantReuse: true},
		{name: "near the window", admit: true, age: recentAnswerWindow - time.Second, wantReuse: true},
		{name: "expired", admit: true, age: recentAnswerWindow},
		{name: "cache served", admit: false},
		{name: "failed", admit: true, err: errors.New("indexer error")},
		{name: "incomplete", admit: true, incomplete: true},
		{name: "partial", admit: true, partial: true},
		{name: "own requests", admit: true, own: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := &searchFlights{followAdmitted: true}
				runBackground(t, g, tc.admit, tc.err, tc.incomplete, tc.partial)
				time.Sleep(tc.age)
				ctx, requests := playCtx(t.Context())
				if tc.own {
					ctx = core.WithOwnSourceRequests(ctx)
				}
				var own atomic.Int32
				var arrived []core.Release
				out, err := g.run(ctx, "k", func(rs []core.Release) { arrived = append(arrived, rs...) }, func(context.Context) ([]core.Release, error) {
					own.Add(1)
					return []core.Release{{ID: "own"}}, nil
				})
				if err != nil || len(out) != 1 {
					t.Fatalf("play got %v, %v", out, err)
				}
				if tc.wantReuse {
					if out[0].ID != "background" || own.Load() != 0 || requests.Reused() != 1 || len(arrived) != 1 {
						t.Fatalf("reuse: got %v, own requests %d, reused %d, arrivals %v", out, own.Load(), requests.Reused(), arrived)
					}
					return
				}
				if out[0].ID != "own" || own.Load() != 1 || requests.Reused() != 0 {
					t.Fatalf("got %v with %d own requests and %d reuses, want Play's own", out, own.Load(), requests.Reused())
				}
			})
		})
	}
}

// A slow background request that the indexer has not admitted never holds
// Play up: Play's own request starts at once and answers first.
func TestSlowBackgroundNeverDelaysPlay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &searchFlights{followAdmitted: true}
		started, release := make(chan struct{}), make(chan struct{})
		bgDone := make(chan struct{})
		go func() {
			defer close(bgDone)
			_, _ = g.run(detailCtx(t.Context()), "k", nil, func(ctx context.Context) ([]core.Release, error) {
				close(started) // queued for a pacer turn: not admitted
				<-release
				noteSearchAdmitted(ctx)
				return []core.Release{{ID: "background"}}, nil
			})
		}()
		<-started
		ctx, _ := playCtx(t.Context())
		begin := time.Now()
		out, err := g.run(ctx, "k", nil, func(context.Context) ([]core.Release, error) {
			time.Sleep(time.Second) // Play's own request
			return []core.Release{{ID: "own"}}, nil
		})
		if err != nil || len(out) != 1 || out[0].ID != "own" || time.Since(begin) != time.Second {
			t.Fatalf("play got %v after %v, want its own answer after 1s", out, time.Since(begin))
		}
		close(release)
		<-bgDone
	})
}

// A source searched through a backend (built-in site, add-on, Stremio)
// shares the same way: Play follows the detail page's admitted search and
// then reuses its answer, so the source is asked once.
func TestPlaySharesBackendSourceSearch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var searches atomic.Int32
		started, release := make(chan struct{}), make(chan struct{})
		backend := funcBackend{search: func(ctx context.Context, req core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
			if err := reserve(ctx, "hit"); err != nil {
				return nil, err
			}
			if searches.Add(1) == 1 {
				close(started)
				<-release
			}
			return []core.Release{{GUID: "g1", Name: "Film.2020.1080p.WEB-DL", NZBURL: "https://site.invalid/nzb/1"}}, nil
		}}
		cfg := config.Indexer{ID: "site", Name: "Site", URL: "https://site.invalid", Kind: config.IndexerKindCardigann, Definition: "fake", Enabled: true}
		c := New(cfg, nil, Options{Backend: func(config.Indexer) (Backend, error) { return backend, nil }})
		req := core.SearchRequest{Type: core.TypeMovie, Title: "Film", Year: 2020, Fresh: true}
		bgDone := make(chan error, 1)
		go func() {
			_, err := c.Search(detailCtx(t.Context()), req)
			bgDone <- err
		}()
		<-started
		ctx, requests := playCtx(t.Context())
		got := make(chan int, 1)
		go func() {
			rs, err := c.Search(ctx, req)
			if err != nil {
				t.Errorf("play search: %v", err)
			}
			got <- len(rs)
		}()
		synctest.Wait()
		close(release)
		if err := <-bgDone; err != nil {
			t.Fatalf("detail search: %v", err)
		}
		if n := <-got; n != 1 || requests.Joined() != 1 {
			t.Fatalf("play got %d releases, joined %d", n, requests.Joined())
		}
		// A second Play moments later reuses the detail search's answer.
		ctx2, requests2 := playCtx(t.Context())
		if rs, err := c.Search(ctx2, req); err != nil || len(rs) != 1 || requests2.Reused() != 1 {
			t.Fatalf("second play: %d releases, reused %d, err %v", len(rs), requests2.Reused(), err)
		}
		if n := searches.Load(); n != 1 {
			t.Fatalf("source searched %d times, want 1", n)
		}
	})
}

type purposeAwareBackend struct{ funcBackend }

func (purposeAwareBackend) SearchDependsOnPurpose(context.Context) bool { return true }

// A backend whose answer depends on the search's purpose is never shared.
func TestPurposeAwareBackendIsNotShared(t *testing.T) {
	var searches atomic.Int32
	backend := purposeAwareBackend{funcBackend{search: func(ctx context.Context, req core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
		if err := reserve(ctx, "hit"); err != nil {
			return nil, err
		}
		searches.Add(1)
		return []core.Release{{GUID: "g1", Name: "Film.2020.1080p.WEB-DL", NZBURL: "https://site.invalid/nzb/1"}}, nil
	}}}
	cfg := config.Indexer{ID: "site", Name: "Site", URL: "https://site.invalid", Kind: config.IndexerKindCardigann, Definition: "fake", Enabled: true}
	c := New(cfg, nil, Options{Backend: func(config.Indexer) (Backend, error) { return backend, nil }})
	req := core.SearchRequest{Type: core.TypeMovie, Title: "Film", Year: 2020, Fresh: true}
	if _, err := c.Search(detailCtx(t.Context()), req); err != nil {
		t.Fatal(err)
	}
	ctx, requests := playCtx(t.Context())
	if _, err := c.Search(ctx, req); err != nil {
		t.Fatal(err)
	}
	if searches.Load() != 2 || requests.Reused() != 0 || requests.Joined() != 0 {
		t.Fatalf("searches %d, reused %d, joined %d", searches.Load(), requests.Reused(), requests.Joined())
	}
}
