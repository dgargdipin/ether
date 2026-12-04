package playback

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestEncoderRecoveryDoesNotDiscoverMoreAlternates(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute), mkv("B", 100_000, time.Minute)}, []string{"A", "B"})
	ps := h.prepare(owner, movieKey, "encoder-recovery-budget")
	s := h.m.lookup(ps.ID)
	g := s.current()
	// A resumed generation may have no previously ranked alternates.
	s.mu.Lock()
	s.alternates = nil
	s.mu.Unlock()
	f := &observedEncoderHLS{repairHLS: &repairHLS{fakeHLS: h.tr.addHLS(ps.ID)}}
	h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return f, true }
	h.resolver.mu.Lock()
	before := h.resolver.calls
	h.resolver.mu.Unlock()

	_, _ = h.m.failoverWith(t.Context(), s, g, time.Second, failoverOpts{encoder: true, quietFailure: true})

	h.resolver.mu.Lock()
	after := h.resolver.calls
	h.resolver.mu.Unlock()
	if after != before || s.current() != g {
		t.Fatalf("speculative encoder recovery ran %d fresh resolves, source changed: %t", after-before, s.current() != g)
	}
}
