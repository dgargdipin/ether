package stream

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// starvedFetcher never answers background checks, as a provider whose
// connections are all taken by playback would.
type starvedFetcher struct {
	*fakeFetcher
	background, viewer atomic.Int32
	asked              chan struct{}
}

func (f *starvedFetcher) Stat(ctx context.Context, id string) (bool, error) {
	if core.IsBackgroundCheck(ctx) {
		if f.background.Add(1) == 1 {
			close(f.asked)
		}
		<-ctx.Done()
		return false, ctx.Err()
	}
	f.viewer.Add(1)
	return f.fakeFetcher.Stat(ctx, id)
}

func startStagedCheck(t *testing.T, required bool) (*starvedFetcher, *core.StagedHealth) {
	t.Helper()
	const part = 1 << 10
	f := &starvedFetcher{fakeFetcher: newFakeFetcher(), asked: make(chan struct{})}
	doc := post(t, f.fakeFetcher, part, postFile{name: "movie.mkv", data: mkvBytes(7, 600*part)})
	e := newTestEngine(t, f, nil, Options{HealthSamples: 60})
	staged := &core.StagedHealth{RequireBeforePlayback: required}
	if ok, err := e.CheckRelease(core.WithStagedHealth(t.Context(), staged), "rel", doc); !ok || err != nil {
		t.Fatalf("first stage = %v, %v", ok, err)
	}
	if !staged.Started() {
		t.Fatal("the check was not staged")
	}
	return f, staged
}

// The rest of a check that playback waits for is the viewer's own work: it
// ends although background work gets no connection at all.
func TestCheckBeforePlaybackNeverWaitsBehindBackgroundWork(t *testing.T) {
	f, staged := startStagedCheck(t, true)
	if err := staged.AwaitForViewer(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := f.background.Load(); n != 0 {
		t.Fatalf("%d articles of a check playback waits for ran as background work", n)
	}
}

// The owner lets playback start after the first stage, but this playback
// cannot: once it waits, the check is its own work.
func TestWaitingPlaybackTakesOverBackgroundCheck(t *testing.T) {
	f, staged := startStagedCheck(t, false)
	<-f.asked
	if err := staged.AwaitForViewer(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// A check nobody waits for stays background work, also while something
// follows its verdict during playback.
func TestCheckNobodyWaitsForStaysInBackground(t *testing.T) {
	f, staged := startStagedCheck(t, false)
	<-f.asked
	first := f.viewer.Load()
	ctx, cancel := context.WithCancel(t.Context())
	followed := make(chan error, 1)
	go func() { followed <- staged.Await(ctx) }()
	select {
	case <-staged.Wanted():
		t.Fatal("following the verdict made the check a viewer's work")
	default:
	}
	cancel()
	if err := <-followed; !errors.Is(err, context.Canceled) {
		t.Fatalf("verdict = %v, want it still open", err)
	}
	if n := f.viewer.Load(); n != first {
		t.Fatalf("%d articles left the background", n-first)
	}
}
