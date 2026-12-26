package playback

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A play request that gives up must not decide for the next one (#304):
// Plex Web drops its decision request, then start.mpd or a retry asks for
// the same title. The next caller joins the running preparation (a single
// open, no inherited context.Canceled). When nobody comes back, the
// prepared source is released once the grace ends.
func TestAbandonedPlayPreparationIsJoinedOrReleased(t *testing.T) {
	for _, rejoin := range []bool{true, false} {
		t.Run(map[bool]string{true: "rejoined", false: "unclaimed"}[rejoin], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := store.OpenTest(t)
				h := newBubbleHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"}, func(h *harness, o *Options) {
					h.db = db
					o.AbandonedPrepareGrace = 200 * time.Millisecond
				})
				e := &ownedTestEngine{Engine: h.engine, openEntered: make(chan struct{}), openRelease: make(chan struct{})}
				var once sync.Once
				unblock := func() { once.Do(func() { close(e.openRelease) }) }
				defer unblock()
				h.m.deps.Engine = e
				caps := defaultCaps("web")

				decision, dropDecision := context.WithCancel(context.Background())
				first := make(chan error, 1)
				go func() {
					_, err := h.m.PrepareWithin(decision, 0, owner, movieKey, caps, "", false)
					first <- err
				}()
				waitRetirementTest(t, e.openEntered, "source open")
				h.m.mu.Lock()
				var original *flight
				for _, f := range h.m.flights {
					original = f
				}
				h.m.mu.Unlock()
				var acquisition context.Context
				if rejoin {
					if original == nil {
						t.Fatal("missing original Play flight")
					}
					var finish func(bool)
					var err error
					acquisition, finish, err = core.BeginOnDemandOpen(
						core.WithOnDemandPlay(t.Context(), original.addonPlay),
						core.Release{ContentID: "test-source"},
					)
					if err != nil {
						t.Fatal(err)
					}
					defer finish(false)
				}
				dropDecision()
				if err := <-first; !errors.Is(err, context.Canceled) {
					t.Fatalf("dropped decision: %v", err)
				}
				if !rejoin {
					unblock()
					waitFor(t, func() bool {
						h.m.mu.Lock()
						defer h.m.mu.Unlock()
						return len(h.m.flights) == 0 && len(h.m.sessions) == 0
					})
					return
				}
				if err := acquisition.Err(); err != nil {
					t.Fatalf("the shared acquisition ended before the retry: %v", err)
				}
				type result struct {
					ps  *core.PlaySession
					err error
				}
				start := make(chan result, 1)
				go func() {
					ps, err := h.m.Prepare(context.Background(), owner, movieKey, caps)
					start <- result{ps, err}
				}()
				waitFor(t, func() bool {
					h.m.mu.Lock()
					defer h.m.mu.Unlock()
					for _, f := range h.m.flights {
						if f.waiters == 1 {
							if f != original {
								t.Fatal("start began a second preparation instead of joining the dropped one")
							}
							return true
						}
					}
					return false
				})
				unblock()
				got := <-start
				if got.err != nil || got.ps == nil {
					t.Fatalf("start after a dropped decision: %+v", got)
				}
				if n := h.engine.openCount(); n != 1 {
					t.Fatalf("opens=%d, want the dropped decision's open reused", n)
				}
			})
		})
	}
}

type abandonedRetryResolver struct {
	core.Resolver
	selector     string
	retryStarted chan struct{}
	failRetry    chan struct{}
}

func (r abandonedRetryResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	if req.Prefer == r.selector {
		return (slotTestResolver{Resolver: r.Resolver, selector: r.selector, release: "A"}).Resolve(ctx, req)
	}
	close(r.retryStarted)
	select {
	case <-r.failRetry:
		return nil, core.ErrNotAvailable
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestPlexRetryKeepsCompatibleAbandonedPreparation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		prefer    string
		capKbps   int
		wantReuse bool
	}{
		{name: "compatible", wantReuse: true},
		{name: "different selection", prefer: core.VersionSelectorPrefix + "different"},
		{name: "tighter cap", capKbps: 2000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := mkv("A", 10_000, time.Minute)
				release.BitrateKbps = 5000
				h := newBubbleHarness(t, []*fakeRelease{release}, []string{"A"}, func(h *harness, o *Options) {
					o.AbandonedPrepareGrace = 500 * time.Millisecond
				})
				engine := &ownedTestEngine{Engine: h.engine, openEntered: make(chan struct{}), openRelease: make(chan struct{})}
				var unblock sync.Once
				defer unblock.Do(func() { close(engine.openRelease) })
				h.m.deps.Engine = engine
				r := abandonedRetryResolver{
					Resolver: h.resolver, selector: core.VersionSelectorPrefix + "original",
					retryStarted: make(chan struct{}), failRetry: make(chan struct{}),
				}
				h.m.deps.Resolver = r
				caps := defaultCaps("plex-retry")
				caps.Protocol = "plex"

				request, cancel := context.WithCancel(t.Context())
				defer cancel()
				decision := make(chan error, 1)
				go func() {
					_, err := h.m.PrepareWithin(request, 0, owner, movieKey, caps, r.selector, false)
					decision <- err
				}()
				waitRetirementTest(t, engine.openEntered, "source open")
				cancel()
				if err := <-decision; !errors.Is(err, context.Canceled) {
					t.Fatalf("abandoned decision = %v", err)
				}
				h.m.mu.Lock()
				var old *flight
				for _, f := range h.m.flights {
					old = f
				}
				h.m.mu.Unlock()
				if old == nil {
					t.Fatal("missing abandoned flight")
				}
				unblock.Do(func() { close(engine.openRelease) })
				waitRetirementTest(t, old.done, "abandoned preparation")
				if old.sess == nil || old.err != nil {
					t.Fatalf("abandoned preparation = %v", old.err)
				}

				caps.MaxBitrateKbps = tc.capKbps
				type result struct {
					ps  *core.PlaySession
					err error
				}
				retry := make(chan result, 1)
				go func() {
					ps, err := h.m.PrepareWithin(t.Context(), 0, owner, movieKey, caps, tc.prefer, false)
					retry <- result{ps, err}
				}()
				waitRetirementTest(t, r.retryStarted, "replacement resolve")
				h.m.mu.Lock()
				graceRemaining := time.Until(old.abandonDeadline)
				h.m.mu.Unlock()
				timer := time.NewTimer(max(0, graceRemaining) + 20*time.Millisecond)
				defer timer.Stop()
				<-timer.C
				if _, exists := h.m.Session(old.sess.id); tc.wantReuse && !exists {
					t.Fatal("grace timer released a compatible preparation during the retry")
				}
				close(r.failRetry)
				got := <-retry
				if !tc.wantReuse {
					if got.ps != nil || !errors.Is(got.err, core.ErrNotAvailable) {
						t.Fatalf("incompatible retry = %+v, %v", got.ps, got.err)
					}
					waitFor(t, func() bool { _, exists := h.m.Session(old.sess.id); return !exists })
					return
				}
				if got.err != nil || got.ps == nil || got.ps.ID != old.sess.id {
					t.Fatalf("retry = %+v, %v, want the prior preparation", got.ps, got.err)
				}
				started, err := h.m.Prepare(t.Context(), owner, movieKey, caps)
				if err != nil || started.ID != old.sess.id || h.engine.openCount() != 1 {
					t.Fatalf("start after retry = %+v, %v, opens = %d", started, err, h.engine.openCount())
				}
			})
		})
	}
}

func TestCanceledPreparationReportsElapsedAttempt(t *testing.T) {
	for _, surface := range []string{"kind", "silo", "jellyfin", "plex-resolver-verdict"} {
		t.Run(surface, func(t *testing.T) {
			h := newHarness(t, nil, nil, func(_ *harness, opts *Options) {
				opts.AbandonedPrepareGrace = 10 * time.Millisecond
			})
			attempts := make(chan Event, 1)
			defer h.m.Subscribe(func(ev Event) {
				if ev.Kind == "attempt" {
					attempts <- ev
				}
			})()
			entered := make(chan struct{}, 1)
			verdict := make(chan struct{})
			want := "The app stopped waiting"
			if surface == "plex-resolver-verdict" {
				want = "No release matched this viewer's quality profile (HD)"
			}
			block := func(ctx context.Context) error {
				entered <- struct{}{}
				if surface == "plex-resolver-verdict" {
					<-verdict
					return &core.NoProfileReleaseError{Profile: "HD"}
				}
				<-ctx.Done()
				return ctx.Err()
			}
			in := core.KindInput{
				Title: &core.Title{Key: movieKey, Title: "Test film"},
				Open:  func(ctx context.Context) (core.MediaSource, error) { return nil, block(ctx) },
			}
			h.m.deps.Resolver = &playProbeFuncResolver{Resolver: h.resolver, fn: func(ctx context.Context, _ core.ResolveRequest) (*core.Resolution, error) {
				return nil, block(ctx)
			}}
			request := t.Context()
			if surface == "silo" {
				request = core.WithExplicitPlay(request)
			} else if surface == "jellyfin" || surface == "plex-resolver-verdict" {
				request = core.WithPlaybackDelivery(request)
			}
			ctx, cancel := context.WithCancel(request)
			defer cancel()
			result := make(chan error, 1)
			go func() {
				caps := defaultCaps("client")
				if surface == "kind" {
					_, err := h.m.PrepareKind(ctx, owner, in, caps)
					result <- err
				} else {
					caps.Protocol = core.Protocol(surface)
					if surface == "plex-resolver-verdict" {
						caps.Protocol = "plex"
					}
					_, err := h.m.PrepareSurface(ctx, owner, movieKey, caps, "", false)
					result <- err
				}
			}()
			waitRetirementTest(t, entered, "source preparation")
			h.clock.Advance(2300 * time.Millisecond)
			cancel()
			err := <-result
			close(verdict)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("prepare returned %v", err)
			}
			select {
			case ev := <-attempts:
				p := ev.Session
				if p.Key != movieKey || p.TitleName == "" || p.Experience == nil ||
					p.Experience.AttemptMS == nil || *p.Experience.AttemptMS != 2300 || ev.Error != want {
					t.Fatalf("attempt = %+v, experience = %+v", ev, p.Experience)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("no failed attempt event")
			}
		})
	}
}
