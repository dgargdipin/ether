package lane

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func nopBudget(context.Context, string, string, int64) error { return nil }

// TestOfFromMarkers builds each context with the real setters the callers
// use and checks the lane, in the order FromMarks documents.
func TestOfFromMarkers(t *testing.T) {
	base := context.Background()
	purpose := func(ctx context.Context, p string) context.Context { return core.WithIndexerPurpose(ctx, p) }
	warm := func(ctx context.Context) context.Context { ctx, _ = core.WithSpeculative(ctx); return ctx }
	promoted := func(ctx context.Context) context.Context {
		ctx, promote := core.WithSpeculative(ctx)
		promote()
		return ctx
	}
	nextEp := func(ctx context.Context, playing func() bool) context.Context {
		return core.WithNextEpisodePreparation(ctx, 7, playing)
	}
	panicking := func() bool { panic("lane.Of called the session check") }
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		lane   Lane
		marked bool
		detail bool
	}{
		{"nothing at all", base, Play, false, false},
		{"explicit play", core.WithExplicitPlay(base), Play, true, false},
		{"playback purpose", purpose(base, core.IndexerPurposePlayback), Play, true, false},
		{"rescue purpose", purpose(base, core.IndexerPurposeRescue), Play, true, false},
		{"promoted warm-up", promoted(purpose(base, core.IndexerPurposeWarmup)), Play, true, false},
		{"untagged other purpose", purpose(base, core.IndexerPurposeOther), Play, false, false},
		// resolver/version_precheck.go:286: a warm-up tag with no speculative marker.
		{"version precheck", purpose(base, core.IndexerPurposeWarmup), Play, false, false},
		{"unpromoted warm-up", warm(purpose(base, core.IndexerPurposeWarmup)), Prepare, false, false},
		{"detail page", purpose(base, core.IndexerPurposeDetail), Prepare, false, true},
		{"detail warm-up", warm(purpose(base, core.IndexerPurposeDetail)), Prepare, false, false},
		{"detail refill", core.WithUnattendedSearch(purpose(base, core.IndexerPurposeDetail)), Background, false, false},
		{"next episode, no session check", nextEp(base, nil), Prepare, false, false},
		{"next episode, session check", nextEp(purpose(base, core.IndexerPurposePlayback), panicking), Prepare, false, false},
		{"next episode warm-up", nextEp(warm(base), panicking), Prepare, false, false},
		{"unattended next-episode prefetch", nextEp(core.WithUnattendedSearch(base), nil), Prepare, false, false},
		{"unattended job", core.WithUnattendedSearch(purpose(base, core.IndexerPurposeWarmup)), Background, false, false},
		{"unattended warm-up", core.WithUnattendedSearch(warm(base)), Background, false, false},
		{"availability", purpose(base, core.IndexerPurposeAvailability), Background, false, false},
		{"availability with quota", core.WithQuotaBudget(purpose(base, core.IndexerPurposeAvailability), nopBudget), Background, false, false},
		{"feed poll", purpose(base, core.IndexerPurposeFeed), Background, false, false},
		{"console", purpose(base, core.IndexerPurposeConsole), Ask, false, false},
		{"test button", purpose(base, core.IndexerPurposeTest), Ask, false, false},
		{"release check", core.WithReleaseHealthCheck(base), Ask, false, false},
		{"look-only probe on a Play", core.WithBackgroundBudget(core.WithExplicitPlay(base), nopBudget), Background, false, false},
		{"background analysis", core.WithBackgroundAnalysis(base), Background, false, false},
		{"keep add", core.WithKeepAdd(base), Ask, false, false},
		{"keep add, console purpose", core.WithKeepAdd(purpose(base, core.IndexerPurposeConsole)), Ask, false, false},
		{"explicit Play with keep mark", core.WithExplicitPlay(core.WithKeepAdd(purpose(base, core.IndexerPurposeConsole))), Play, true, false},
		{"keep add under a background check", core.WithBackgroundBudget(core.WithKeepAdd(base), nopBudget), Background, false, false},
		{"kept background", core.WithKeptBackground(base), BackgroundKept, false, false},
		{"kept background, explicit play", core.WithKeptBackground(core.WithExplicitPlay(base)), Play, true, false},
		{"analysis of a next episode", core.WithBackgroundAnalysis(nextEp(base, panicking)), Background, false, false},
	} {
		r := Of(tc.ctx)
		if r.Lane != tc.lane || r.Marked != tc.marked || r.Detail != tc.detail || r.Live || r.Asked {
			t.Errorf("%s: got lane %s marked %v detail %v live %v asked %v, want %s %v %v",
				tc.name, r.Lane, r.Marked, r.Detail, r.Live, r.Asked, tc.lane, tc.marked, tc.detail)
		}
	}
}

func TestOfMatchesFromMarks(t *testing.T) {
	ctx := core.WithUnattendedSearch(core.WithIndexerPurpose(context.Background(), core.IndexerPurposeWarmup))
	r := Of(ctx)
	if r != FromMarks(MarkUnattended, PurposeWarmup) {
		t.Fatalf("Of = %+v", r)
	}
	if r.WithLive(true, false).Live {
		t.Fatal("a check the site did not ask cannot be live")
	}
}

func TestOfAllocatesNothing(t *testing.T) {
	ctx, _ := core.WithSpeculative(core.WithIndexerPurpose(core.WithExplicitPlay(context.Background()), core.IndexerPurposeWarmup))
	if n := testing.AllocsPerRun(100, func() { _ = Of(ctx) }); n != 0 {
		t.Fatalf("Of allocated %v times", n)
	}
}
