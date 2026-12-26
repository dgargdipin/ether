package playback

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type uncheckedLeadResolver struct{ *deferredHealthResolver }

func (r uncheckedLeadResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	res, err := r.deferredHealthResolver.Resolve(ctx, req)
	if err == nil && res.Release.ID == "A" {
		res.UnverifiedPlaybackFallback = true
	}
	return res, err
}

// Every check ran out of time and the copy opened instead is broken. The
// next copies open side by side, never more than three at once.
func TestCopiesOpenTogetherAfterUncheckedLeadFails(t *testing.T) {
	a := mkv("A", 20_000, time.Minute)
	a.OpenErr = core.ErrArticleMissing
	releases, ids := []*fakeRelease{a}, []string{"A"}
	for _, id := range []string{"B", "C", "D", "E"} {
		releases, ids = append(releases, mkv(id, 20_000, time.Minute)), append(ids, id)
	}
	h := newHarness(t, releases, ids, func(h *harness, _ *Options) {
		h.testEngine = &contextEngine{h.engine}
		h.testResolver = uncheckedLeadResolver{&deferredHealthResolver{fakeResolver: h.resolver}}
	})
	var mu sync.Mutex
	active, most := 0, 0
	together := make(chan struct{})
	allOpen := sync.OnceFunc(func() { close(together) })
	h.m.deps.FetchNZB = func(ctx context.Context, r core.Release) ([]byte, error) {
		mu.Lock()
		active++
		if most = max(most, active); active == failoverRaceWidth {
			allOpen()
		}
		mu.Unlock()
		defer func() {
			mu.Lock()
			active--
			mu.Unlock()
		}()
		select {
		case <-together:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if r.ID != "E" {
			return nil, core.ErrArticleMissing
		}
		return []byte("nzb-" + r.ID), nil
	}
	caps := defaultCaps("vela-unchecked-lead")
	caps.Protocol = "vela"
	ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), owner, movieKey, caps, "", false)
	if err != nil || ps.Resolution.Release.ID != "E" {
		t.Fatalf("Play = %+v, %v; want E", ps, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if most != failoverRaceWidth {
		t.Fatalf("%d copies opened at once, want %d", most, failoverRaceWidth)
	}
}
