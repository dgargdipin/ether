package playback

import (
	"io"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPrerollFailureDoesNotBlockExactPlay(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute)}, nil)
	ctx := core.WithExplicitPlay(t.Context())
	caps := defaultCaps("preroll-client")
	const release = "A"
	failures := 0
	defer h.m.Subscribe(func(ev Event) {
		if ev.Session != nil && ev.Session.Experience != nil && ev.Session.Experience.StartFailure != "" {
			failures++
		}
	})()
	_, initial := h.m.PrepareSurface(core.WithPrerollPreparation(ctx), owner, movieKey, caps, release, true)
	if !core.PrerollSourceFailed(initial) {
		t.Fatalf("pre-roll preparation should establish source failure, got %v", initial)
	}
	if failures != 0 {
		t.Fatalf("pre-roll preparation published %d failed starts", failures)
	}
	calls := h.resolver.callCount()
	h.resolver.mu.Lock()
	h.resolver.candidates = newFakeResolver(release).candidates
	h.resolver.mu.Unlock()
	got, err := h.m.PrepareWithin(ctx, 0, owner, movieKey, caps, release, true)
	if err != nil || got == nil || !got.Resolution.AcceptsVersion(release) || h.resolver.callCount() == calls {
		t.Fatalf("main play should find the release warm-up missed, got %+v, %v after %d resolves", got, err, h.resolver.callCount()-calls)
	}
}

func TestCinemaFeatureStartsClockAfterIntros(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute)}, []string{"A"})
	ctx := core.WithExplicitPlay(t.Context())
	caps := defaultCaps("cinema-client")
	caps.Protocol = "jellyfin"
	prepared, err := h.m.PrepareSurface(core.WithPrerollPreparation(ctx), owner, movieKey, caps, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Experience != nil && prepared.Experience.Requested {
		t.Fatalf("preparation marked as playback: %+v", prepared.Experience)
	}
	h.clock.Advance(4*time.Minute + 30*time.Second)
	requested := h.clock.Now()
	feature, err := h.m.PrepareSurface(ctx, owner, movieKey, caps, "", false)
	if err != nil || feature.ID != prepared.ID {
		t.Fatalf("feature did not reuse its preparation: %v, %v", feature, err)
	}
	h.m.NotePlayRequest(feature.ID, requested)
	h.m.JellyfinSessionProgress(feature.ID, 0, "playing", true)
	s := h.m.lookup(feature.ID)
	g := s.current()
	const firstMedia = 4096
	g.mu.Lock()
	g.info.StartupMedia = core.MediaByteSpan{Start: firstMedia, End: 100_000}
	g.info.Estimated = false
	g.mu.Unlock()
	if err := h.m.streamClientRange(ctx, io.Discard, s, g, 0, firstMedia, false, false, nil); err != nil {
		t.Fatal(err)
	}
	if p, ok := h.m.Session(feature.ID); !ok || p.Experience == nil || p.StartupMediaServed || p.Experience.Pictured {
		t.Fatalf("header write started the feature clock: %+v", p)
	}
	h.clock.Advance(1500 * time.Millisecond)
	if err := h.m.streamClientRange(ctx, io.Discard, s, g, firstMedia, 1, false, false, nil); err != nil {
		t.Fatal(err)
	}
	p, ok := h.m.Session(feature.ID)
	if !ok || !p.StartupMediaServed || p.Experience == nil || !p.Experience.Pictured || p.Experience.StartFailure != "" ||
		p.Experience.StartTime != 1500*time.Millisecond {
		t.Fatalf("expected 1.5s TTFF from feature request to media, got %+v", p)
	}
}
