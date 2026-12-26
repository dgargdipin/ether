package tmdb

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
)

type keepTransport struct {
	mode atomic.Int32 // 0 healthy, 1 transport error, 2 HTTP 503
	hits atomic.Int64
}

func (p *keepTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	p.hits.Add(1)
	switch p.mode.Load() {
	case 1:
		return nil, errors.New("dial tcp: connection refused")
	case 2:
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}, Request: r}, nil
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":603,"title":"x"}`)), Header: http.Header{}, Request: r}, nil
}

func keepCtx(ctx context.Context) context.Context {
	return core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep)
}

func TestKeepBreaker(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  int32
		calls int
	}{{"transport", 1, 1}, {"unavailable", 2, breakerThreshold}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rt := &keepTransport{}
				c := New("k", nil, WithTestTransport(rt))
				defer c.Close()
				keep, play := keepCtx(t.Context()), core.WithExplicitPlay(t.Context())
				if !IsBackground(keep) || IsBackground(play) {
					t.Error("Keep must leave the viewer reserve intact")
				}
				rt.mode.Store(tc.mode)
				for range tc.calls {
					if _, err := c.MovieDetails(keep, 603); err == nil || errors.Is(err, ErrUnavailable) {
						t.Fatal("expected upstream failure", err)
					}
				}
				rt.mode.Store(0)
				before := rt.hits.Load()
				if _, err := c.MovieDetails(keep, 603); !errors.Is(err, ErrUnavailable) || rt.hits.Load() != before {
					t.Fatal("Keep failed to back off", err)
				}
				if m, err := c.MovieDetails(play, 604); err != nil || m.Title != "x" || rt.hits.Load() == before {
					t.Fatal("Play blocked", err)
				}
				if _, err := c.MovieDetails(keep, 603); !errors.Is(err, ErrUnavailable) {
					t.Error("Play reset Keep", err)
				}
				time.Sleep(breakerCooldown)
				before = rt.hits.Load()
				for range 2 {
					if m, err := c.MovieDetails(keep, 603); err != nil || m.ID != 603 || m.Title != "x" {
						t.Fatal("recovery", m, err)
					}
				}
				if rt.hits.Load() != before+1 {
					t.Error("repeated a completed request")
				}
			})
		})
	}
}

func TestKeepRespectsPlayBreaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := &keepTransport{}
		c := New("k", nil, WithTestTransport(rt))
		defer c.Close()
		rt.mode.Store(1)
		if _, err := c.MovieDetails(core.WithExplicitPlay(t.Context()), 603); err == nil {
			t.Fatal("expected failure")
		}
		before := rt.hits.Load()
		rt.mode.Store(0)
		if _, err := c.MovieDetails(keepCtx(t.Context()), 604); !errors.Is(err, ErrUnavailable) || rt.hits.Load() != before {
			t.Fatal("ignored Play outage", err)
		}
	})
}

func TestMetadataPriority(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name       string
		ctx        context.Context
		background bool
	}{
		{"unmarked", ctx, false},
		{"catalog", Background(ctx), true},
		{"viewer", core.WithExplicitPlay(ctx), false},
		{"viewer with hint", core.WithExplicitPlay(core.WithKeptBackground(ctx)), false},
	} {
		if got := IsBackground(tc.ctx); got != tc.background {
			t.Errorf("%s background = %v", tc.name, got)
		}
	}
}

type hookTransport struct {
	mode atomic.Int32 // 1 transport error, 2 HTTP 503
	hits atomic.Int64
	hook func(hit int64)
}

func (p *hookTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	hit := p.hits.Add(1)
	if p.hook != nil {
		p.hook(hit)
	}
	if p.mode.Load() == 1 {
		return nil, errors.New("dial tcp: connection refused")
	}
	return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}, Request: r}, nil
}

// When the viewer breaker opens during Keep's retry ladder, Keep stops
// before its next sleep and before taking another rate-limit token. Play's
// ladder does not look at Keep's breaker.
func TestKeepStopsOnPlayBreakerMidRetry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     int32
		play     bool          // run the request as Play, with Keep's breaker opening
		own      bool          // Keep's own breaker opens (a concurrent Keep failure, or this one)
		primed   int           // Keep failures recorded before the request
		openAt   time.Duration // when the other breaker opens: 0 during the first attempt
		hits     int64
		slept    time.Duration
		takeLeft float64 // tokens left of 40
	}{
		{name: "503", mode: 2, hits: 1, takeLeft: 39},
		{name: "transport", mode: 1, hits: 1, takeLeft: 39},
		{name: "during the sleep", mode: 2, openAt: 100 * time.Millisecond, hits: 1, slept: 500 * time.Millisecond, takeLeft: 39},
		{name: "Play ignores Keep's breaker", mode: 2, play: true, hits: 4, slept: 3500 * time.Millisecond, takeLeft: 36},
		{name: "Keep's breaker opens during the sleep", mode: 2, own: true, openAt: 100 * time.Millisecond, hits: 1, slept: 500 * time.Millisecond, takeLeft: 39},
		{name: "Keep's own transport failure opens its breaker", mode: 1, own: true, primed: breakerThreshold - 1, hits: 1, takeLeft: 39},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rt := &hookTransport{}
				rt.mode.Store(tc.mode)
				c := New("k", nil, WithTestTransport(rt), WithRateLimit(0.0001, 40))
				defer c.Close()
				other := &c.brk
				ctx := keepCtx(t.Context())
				if tc.play {
					other, ctx = &c.keepBrk, core.WithExplicitPlay(t.Context())
				}
				if tc.own {
					other = &c.keepBrk
				}
				for range tc.primed {
					c.keepBrk.failure(time.Now())
				}
				open := func() {
					for range breakerThreshold {
						other.failure(time.Now())
					}
				}
				rt.hook = func(hit int64) {
					if hit != 1 || tc.primed > 0 {
						return
					}
					if tc.openAt == 0 {
						open()
					} else {
						time.AfterFunc(tc.openAt, open)
					}
				}
				start := time.Now()
				if _, err := c.MovieDetails(ctx, 603); err == nil {
					t.Fatal("expected failure")
				}
				c.lim.mu.Lock()
				left := c.lim.tokens
				c.lim.mu.Unlock()
				if rt.hits.Load() != tc.hits || time.Since(start) != tc.slept || left < tc.takeLeft || left >= tc.takeLeft+1 {
					t.Fatalf("hits %d slept %v tokens left %.4f", rt.hits.Load(), time.Since(start), left)
				}
			})
		})
	}
}
