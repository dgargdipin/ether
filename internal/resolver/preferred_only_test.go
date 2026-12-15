package resolver

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

type wrongContentIndexer struct{ fakeIndexer }

func (*wrongContentIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return nil, core.ErrWrongContent
}

func TestExactTorrentFailureUpdatesVersionHealth(t *testing.T) {
	rel := movieReleases()[1]
	rel.Protocol = core.ProtocolTorrent
	idx := &wrongContentIndexer{fakeIndexer: fakeIndexer{releases: []core.Release{rel}}}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	caps := webCaps()
	caps.Protocol = "vela"
	req := core.ResolveRequest{Title: matrixTitle(), Client: caps, Prefer: rel.ID, PreferredOnly: true}
	if got, err := svc.Resolve(t.Context(), req); !errors.Is(err, core.ErrNotAvailable) || got != nil {
		t.Fatalf("exact resolve = %+v, %v", got, err)
	}
	if !svc.VersionSourceUnavailable(req.Title.Key, rel) || svc.VersionSourceUnavailable(core.MovieKey(1), rel) {
		t.Fatal("wrong file did not mark only the exact title's version unavailable")
	}
	if !svc.recentlyFailedGrabKey(versionSourceKey(req.Title.Key, rel.ID)) {
		t.Fatal("wrong-file refusal did not enter durable version health memory")
	}
}

// A remembered healthy source belongs to playback. The resolver checks the
// explicit pick without paying to validate a fresh fallback it will discard.
func TestPreferredOnlyDoesNotValidateAutomaticFallback(t *testing.T) {
	var checks atomic.Int64
	svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{unhealthy: map[string]bool{"sd720": true}, checks: &checks}, nil, testCfg(), Options{})
	defer svc.Close()
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), Prefer: "sd720", PreferredOnly: true}
	got, err := svc.Resolve(context.Background(), req)
	if !errors.Is(err, core.ErrNotAvailable) || got != nil {
		t.Fatalf("preferred-only result %+v %v", got, err)
	}
	if checks.Load() != 1 {
		t.Fatalf("validated a fallback: checks=%d", checks.Load())
	}
	req.PreferredOnly = false
	got, err = svc.Resolve(context.Background(), req)
	if err != nil || got == nil || got.Release.ID == "sd720" {
		t.Fatalf("normal fallback contract lost %+v %v", got, err)
	}
}

type exactDebridIndexer struct{ fakeIndexer }

func (*exactDebridIndexer) FetchNZB(_ context.Context, rel core.Release) ([]byte, error) {
	return (&debrid.Payload{ReleaseID: rel.ID, InfoHash: rel.InfoHash, Path: rel.Name + ".mkv", Size: rel.Size}).Encode(), nil
}

func TestPreferredOnlyDebridHealth(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check windowHealth
		play  bool
	}{
		{"timeout", func(ctx context.Context, _ string) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		}, true},
		{"canceled probe", func(context.Context, string) (bool, error) {
			return false, context.Canceled
		}, true},
		{"confirmed unhealthy", func(context.Context, string) (bool, error) {
			return false, nil
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := torrent(continuationReleases(1)[0])
				idx := &exactDebridIndexer{fakeIndexer: fakeIndexer{releases: []core.Release{release}}}
				s := New(idx, tc.check, nil, testCfg(), Options{})
				defer s.Close()
				ctx := core.WithExplicitPlay(t.Context())
				req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), Prefer: release.ID, PreferredOnly: true}
				res, err := s.Resolve(ctx, req)
				if tc.play {
					if err != nil || res == nil || !debrid.IsPayload(res.NZB) {
						t.Fatalf("expected the acquired payload to play, got %+v, %v", res, err)
					}
					assertUnverifiedPlay(t, s, res, release.ID)
				} else if !errors.Is(err, core.ErrNotAvailable) || res != nil {
					t.Fatalf("expected ErrNotAvailable, got %+v, %v", res, err)
				}
			})
		})
	}
}

func TestExplicitPickHealthMode(t *testing.T) {
	t.Run("optimistic foreground preferred usenet", func(t *testing.T) {
		cfg := testCfg()
		cfg.Resolver.OptimisticStart = true
		h := backgroundBadHealth{entered: make(chan struct{}), release: make(chan struct{})}
		svc := New(&fakeIndexer{releases: movieReleases()}, h, nil, cfg, Options{})
		defer svc.Close()

		res, err := svc.Resolve(core.WithExplicitPlay(t.Context()), core.ResolveRequest{
			Title:         matrixTitle(),
			Client:        webCaps(),
			Prefer:        "sd720",
			PreferredOnly: true,
		})
		if err != nil || res == nil || res.Release.ID != "sd720" {
			t.Fatalf("optimistic preferred-only = %+v, %v", res, err)
		}
		if len(res.Alternates) != 0 {
			t.Fatalf("preferred-only alternates = %+v, want none", res.Alternates)
		}

		if !res.DeferredPlaybackHealth || res.HealthVerified {
			t.Fatalf("expected playback to confirm the opening before full health: %+v", res)
		}
		svc.CheckDeferredPlaybackHealth(res) // playback calls this after opening
		<-h.entered
		close(h.release)
		svc.bgWG.Wait()
		if !svc.isBad("sd720") {
			t.Fatal("background failure did not mark preferred Usenet release bad")
		}
		if retry, err := svc.Resolve(core.WithExplicitPlay(t.Context()), core.ResolveRequest{
			Title:         matrixTitle(),
			Client:        webCaps(),
			Prefer:        "sd720",
			PreferredOnly: true,
		}); !errors.Is(err, core.ErrNotAvailable) || retry != nil {
			t.Fatalf("retry after mark-bad = %+v, %v, want ErrNotAvailable", retry, err)
		}
	})

	t.Run("optimistic foreground preferred-only version slot", func(t *testing.T) {
		cfg := testCfg()
		cfg.Resolver.OptimisticStart = true
		cfg.Resolver.AlternativesPerResolution = true
		h := backgroundBadHealth{entered: make(chan struct{}), release: make(chan struct{})}
		svc := New(&fakeIndexer{releases: movieReleases()}, h, nil, cfg, Options{})
		defer svc.Close()

		slot720 := versionSlot{Kind: "tier", Height: 720}.id()
		ctx := core.WithExplicitPlay(core.WithVersionOffer(t.Context(), slot720, movieReleases()[2]))
		res, err := svc.Resolve(ctx, core.ResolveRequest{
			Title:         matrixTitle(),
			Client:        webCaps(),
			Prefer:        slot720,
			PreferredOnly: true,
		})
		if err != nil || res == nil || res.Release.ID != "sd720" {
			t.Fatalf("optimistic slot preferred-only = %+v, %v", res, err)
		}
		if len(res.Alternates) != 0 {
			t.Fatalf("preferred-only slot alternates = %+v, want none", res.Alternates)
		}

		<-h.entered
		close(h.release)
		svc.bgWG.Wait()
		if !svc.isBad("sd720") {
			t.Fatal("background failure did not mark preferred slot Usenet release bad")
		}
	})

	t.Run("synchronous guards stay sync under optimisticStart", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			debrid bool
			pin    bool
			ctx    func(context.Context) (context.Context, func())
		}{
			{name: "debrid", debrid: true, ctx: func(ctx context.Context) (context.Context, func()) {
				return core.WithExplicitPlay(ctx), func() {}
			}},
			{name: "speculative", ctx: func(ctx context.Context) (context.Context, func()) {
				return core.WithSpeculative(ctx)
			}},
			{name: "background", ctx: func(ctx context.Context) (context.Context, func()) {
				return core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return nil }), func() {}
			}},
			{name: "channel availability", ctx: func(ctx context.Context) (context.Context, func()) {
				return context.WithValue(core.WithExplicitPlay(ctx), channelAvailabilityKey{}, true), func() {}
			}},
			{name: "owner pin", pin: true, ctx: func(ctx context.Context) (context.Context, func()) {
				return core.WithExplicitPlay(ctx), func() {}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := testCfg()
				cfg.Resolver.OptimisticStart = true
				var checks atomic.Int64
				rel := movieReleases()[2]
				var idx core.Indexer = &fakeIndexer{releases: movieReleases()}
				if tc.debrid {
					rel = torrent(movieReleases()[1])
					idx = &exactDebridIndexer{fakeIndexer: fakeIndexer{releases: []core.Release{rel}}}
				}
				svc := New(idx, fakeHealth{unhealthy: map[string]bool{rel.ID: true}, checks: &checks}, nil, cfg, Options{})
				defer svc.Close()
				if tc.pin {
					if _, err := svc.Pin(t.Context(), matrixTitle().Key, matrixTitle().Title, rel, ""); err != nil {
						t.Fatal(err)
					}
				}

				ctx, cancel := tc.ctx(t.Context())
				defer cancel()
				res, err := svc.Resolve(ctx, core.ResolveRequest{
					Title:         matrixTitle(),
					Client:        webCaps(),
					Prefer:        rel.ID,
					PreferredOnly: true,
				})
				if tc.pin {
					var pinErr *core.PinnedReleaseError
					if !errors.As(err, &pinErr) || res != nil {
						t.Fatalf("expected PinnedReleaseError, got %+v, %v", res, err)
					}
				} else if !errors.Is(err, core.ErrNotAvailable) || res != nil {
					t.Fatalf("expected ErrNotAvailable, got %+v, %v", res, err)
				}
				if checks.Load() != 1 {
					t.Fatalf("expected synchronous health check count 1, got %d", checks.Load())
				}
			})
		}
	})

	t.Run("fixed Play defers full health even when optimisticStart is off", func(t *testing.T) {
		cfg := testCfg()
		cfg.Resolver.OptimisticStart = false
		var checks atomic.Int64
		svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{checks: &checks}, nil, cfg, Options{})
		defer svc.Close()

		res, err := svc.Resolve(core.WithExplicitPlay(t.Context()), core.ResolveRequest{
			Title:         matrixTitle(),
			Client:        webCaps(),
			Prefer:        "sd720",
			PreferredOnly: true,
		})
		if err != nil || res == nil {
			t.Fatalf("inconclusive explicit pick = %+v, %v", res, err)
		}
		if !res.DeferredPlaybackHealth || res.HealthVerified || checks.Load() != 0 {
			t.Fatalf("fixed Play = %+v, checks = %d", res, checks.Load())
		}
	})

	t.Run("ranked Play still rejects an unhealthy lead", func(t *testing.T) {
		cfg := testCfg()
		cfg.Resolver.OptimisticStart = false
		svc := New(&fakeIndexer{releases: continuationReleases(2)}, fakeHealth{unhealthy: map[string]bool{"source00": true}}, nil, cfg, Options{})
		defer svc.Close()
		res, err := svc.Resolve(core.WithExplicitPlay(t.Context()), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
		if err != nil || res == nil || res.Release.ID != "source01" || !res.HealthVerified || res.DeferredPlaybackHealth {
			t.Fatalf("ranked Play = %+v, %v", res, err)
		}
	})
}
