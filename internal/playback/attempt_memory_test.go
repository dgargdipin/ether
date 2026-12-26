package playback

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type delayedOpenEngine struct {
	core.Engine
	blockID string
	block   atomic.Bool
}

func (e *delayedOpenEngine) Open(ctx context.Context, releaseID string, nzb []byte) (core.MediaSource, error) {
	if releaseID == e.blockID && e.block.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return e.Engine.Open(ctx, releaseID, nzb)
}

func TestAttemptDeadlineRemembersStalledCandidateForNextPress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var delayed *delayedOpenEngine
		h := newBubbleHarness(t,
			[]*fakeRelease{
				mkv("slow", 200_000, time.Minute),
				mkv("mirror", 200_000, time.Minute),
				mkv("repost", 200_000, time.Minute),
				mkv("healthy", 200_000, time.Minute),
			},
			[]string{"slow", "mirror", "repost", "healthy"},
			func(h *harness, o *Options) {
				o.PrepareTimeout = 100 * time.Millisecond
				delayed = &delayedOpenEngine{Engine: h.engine, blockID: "slow"}
				delayed.block.Store(true)
				h.testEngine = delayed
			},
		)

		// Give "slow" and "mirror" the same ContentID (identical NZB article set on
		// another indexer), while "repost" has the same scene release name as "slow"
		// with a distinct NZB article set.
		h.resolver.mu.Lock()
		h.resolver.candidates[0].ContentID = "nzb:1111111111111111111111111111111111111111111111111111111111111111"
		h.resolver.candidates[1].ContentID = "nzb:1111111111111111111111111111111111111111111111111111111111111111"
		h.resolver.candidates[2].Name = h.resolver.candidates[0].Name
		h.resolver.candidates[2].ContentID = "nzb:2222222222222222222222222222222222222222222222222222222222222222"
		h.resolver.mu.Unlock()

		caps := defaultCaps("shield-tv")
		caps.Protocol = "plex"

		// First Play press: "slow" blocks in Open until the attempt deadline expires.
		ps1, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps)
		if ps1 != nil || !errors.Is(err, core.ErrPlaybackSourceTimeout) {
			t.Fatalf("first press = (%+v, %v), want ErrPlaybackSourceTimeout", ps1, err)
		}
		if h.resolver.isBad("slow") {
			t.Fatal("transient open timeout permanently marked release bad")
		}
		if h.m.titleReleaseRejected(t.Context(), movieKey, core.Release{ID: "slow"}) {
			t.Fatal("transient open timeout recorded permanent title rejection")
		}

		// Second Play press seconds later: "slow" and its identical-content "mirror"
		// are excluded transiently, while "repost" (same scene name, distinct NZB)
		// remains eligible and plays immediately.
		ps2, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps)
		if err != nil {
			t.Fatalf("second press failed: %v", err)
		}
		if ps2.Resolution.Release.ID != "repost" {
			t.Fatalf("second press selected %q, want repost (skipping slow and mirror without banning same-name repost)", ps2.Resolution.Release.ID)
		}
		h.m.Stop(ps2.ID)

		h.resolver.mu.Lock()
		lastExcludes := slices.Clone(h.resolver.excludes[len(h.resolver.excludes)-1])
		lastExcludeRels := slices.Clone(h.resolver.excludeReleases[len(h.resolver.excludeReleases)-1])
		h.resolver.mu.Unlock()
		if !slices.Contains(lastExcludes, "slow") {
			t.Fatalf("second press Resolve excludes = %v, want slow included", lastExcludes)
		}
		if len(lastExcludeRels) == 0 {
			t.Fatal("second press Resolve excludeReleases was empty, want content identity")
		}

		// After slowSourceTTL expires, "slow" becomes eligible again. Press as a
		// different viewer: the owner's own press would legitimately continue
		// the copy that just played ("repost") through the last-played and warm
		// reuse paths, which are not what this cooldown governs. A fresh viewer
		// has no remembered source, so the press resolves afresh and proves the
		// expired transient entry no longer excludes "slow".
		delayed.block.Store(false)
		h.clock.Advance(slowSourceTTL)
		ps3, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), friend, movieKey, caps)
		if err != nil {
			t.Fatalf("third press after cooldown failed: %v", err)
		}
		if ps3.Resolution.Release.ID != "slow" {
			t.Fatalf("third press after cooldown selected %q, want slow", ps3.Resolution.Release.ID)
		}
		h.m.Stop(ps3.ID)

		h.resolver.mu.Lock()
		thirdExcludes := slices.Clone(h.resolver.excludes[len(h.resolver.excludes)-1])
		h.resolver.mu.Unlock()
		if slices.Contains(thirdExcludes, "slow") {
			t.Fatalf("third press Resolve excludes = %v, want slow eligible after cooldown", thirdExcludes)
		}
	})
}

func TestSoleCopyTransientTimeoutStillPlayableOnNextPress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var delayed *delayedOpenEngine
		h := newBubbleHarness(t,
			[]*fakeRelease{mkv("only", 200_000, time.Minute)},
			[]string{"only"},
			func(h *harness, o *Options) {
				o.PrepareTimeout = 100 * time.Millisecond
				delayed = &delayedOpenEngine{Engine: h.engine, blockID: "only"}
				delayed.block.Store(true)
				h.testEngine = delayed
			},
		)

		caps := defaultCaps("shield-sole")
		caps.Protocol = "plex"

		if ps, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps); ps != nil || !errors.Is(err, core.ErrPlaybackSourceTimeout) {
			t.Fatalf("first press = (%+v, %v), want ErrPlaybackSourceTimeout", ps, err)
		}

		// When "only" is the sole available copy for Auto, the next press retries it
		// after the excluded pass finds no alternates rather than failing for 2m.
		delayed.block.Store(false)
		ps, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps)
		if err != nil {
			t.Fatalf("second press on sole copy failed: %v", err)
		}
		if ps.Resolution.Release.ID != "only" {
			t.Fatalf("second press selected %q, want only", ps.Resolution.Release.ID)
		}
		h.m.Stop(ps.ID)
	})
}

// An Auto press that times out on a copy must not convert the viewer's
// later explicit pick of that same copy into Auto: transient attempt memory
// steers automatic choices only, never a pick the viewer made.
func TestTransientTimeoutDoesNotLatchExplicitPick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var delayed *delayedOpenEngine
		h := newBubbleHarness(t,
			[]*fakeRelease{
				mkv("slow", 200_000, time.Minute),
				mkv("healthy", 200_000, time.Minute),
			},
			[]string{"slow", "healthy"},
			func(h *harness, o *Options) {
				o.PrepareTimeout = 100 * time.Millisecond
				delayed = &delayedOpenEngine{Engine: h.engine, blockID: "slow"}
				delayed.block.Store(true)
				h.testEngine = delayed
			},
		)

		caps := defaultCaps("shield-explicit-pick")
		caps.Protocol = "plex"

		// Auto press: "slow" stalls in Open until the attempt deadline, which
		// records the transient memory.
		if ps, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps); ps != nil || !errors.Is(err, core.ErrPlaybackSourceTimeout) {
			t.Fatalf("auto press = (%+v, %v), want ErrPlaybackSourceTimeout", ps, err)
		}

		// The viewer opens the version menu and picks the stalled copy. The copy
		// answers now, and the pick must play it instead of silently becoming
		// Auto (which would exclude "slow" and play "healthy").
		delayed.block.Store(false)
		ps, err := h.m.PrepareVariant(core.WithExplicitPlay(t.Context()), owner, movieKey, caps, "slow")
		if err != nil {
			t.Fatalf("explicit pick after auto timeout failed: %v", err)
		}
		if ps.Resolution.Release.ID != "slow" {
			t.Fatalf("explicit pick selected %q, want slow (transient memory latched the pick to Auto)", ps.Resolution.Release.ID)
		}
		h.m.Stop(ps.ID)

		h.resolver.mu.Lock()
		prefers := slices.Clone(h.resolver.prefers)
		h.resolver.mu.Unlock()
		if !slices.Contains(prefers, "slow") {
			t.Fatalf("Resolve prefers = %v, want the explicit pick slow to reach the resolver", prefers)
		}
	})
}

func TestTimedOutPlexTapRemembersCandidateForPlay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var delayed *delayedOpenEngine
		openEntered := make(chan struct{})
		h := newBubbleHarness(t,
			[]*fakeRelease{
				mkv("slow", 200_000, time.Minute),
				mkv("healthy", 200_000, time.Minute),
			},
			[]string{"slow", "healthy"},
			func(h *harness, o *Options) {
				o.PrepareTimeout = 150 * time.Millisecond
				delayed = &delayedOpenEngine{Engine: h.engine, blockID: "slow"}
				delayed.block.Store(true)
				h.testEngine = openNotifyEngine{Engine: delayed, target: "slow", notify: openEntered}
			},
		)

		caps := defaultCaps("shield-tap")
		caps.Protocol = "plex"
		tapCtx := core.WithPlexTapPreparation(t.Context())
		h.m.Prewarm(tapCtx, owner, movieKey, caps, core.PrewarmOptions{Reason: core.PrewarmDetail, PlayIntent: true})

		select {
		case <-openEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("tap prewarm never entered Open for slow")
		}

		// Joining Prepare times out waiting on the stalled tap open of "slow".
		ps1, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps)
		if ps1 != nil || !errors.Is(err, core.ErrPlaybackSourceTimeout) {
			t.Fatalf("first press joining stalled tap = (%+v, %v), want ErrPlaybackSourceTimeout", ps1, err)
		}

		// Next press skips "slow" in both tap Prewarm and Prepare, selecting "healthy".
		ps2, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps)
		if err != nil {
			t.Fatalf("second press failed: %v", err)
		}
		if ps2.Resolution.Release.ID != "healthy" {
			t.Fatalf("second press selected %q, want healthy", ps2.Resolution.Release.ID)
		}
		h.m.Stop(ps2.ID)
	})
}

type openNotifyEngine struct {
	core.Engine
	target string
	notify chan struct{}
}

func (e openNotifyEngine) Open(ctx context.Context, releaseID string, nzb []byte) (core.MediaSource, error) {
	if releaseID == e.target {
		select {
		case <-e.notify:
		default:
			close(e.notify)
		}
	}
	return e.Engine.Open(ctx, releaseID, nzb)
}
