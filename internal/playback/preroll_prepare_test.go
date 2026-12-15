package playback

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPrerollFailureHandsOffToExactPlay(t *testing.T) {
	h := newHarness(t, nil, nil)
	ctx := core.WithExplicitPlay(t.Context())
	caps := defaultCaps("preroll-client")
	const release = "missing"
	_, initial := h.m.PrepareSurface(core.WithPrerollPreparation(ctx), owner, movieKey, caps, release, true)
	if !core.PrerollSourceFailed(initial) {
		t.Fatalf("pre-roll preparation should establish source failure, got %v", initial)
	}
	calls := h.resolver.callCount()
	_, err := h.m.PrepareWithin(ctx, 0, owner, movieKey, caps, release, true)
	if err != initial || h.resolver.callCount() != calls {
		t.Fatalf("main play should reuse pre-roll failure, got %v after %d resolves", err, h.resolver.callCount()-calls)
	}
	_, _ = h.m.PrepareWithin(ctx, 0, owner, movieKey, caps, release, true)
	if h.resolver.callCount() == calls {
		t.Fatal("a fresh play attempt should retry")
	}
}
