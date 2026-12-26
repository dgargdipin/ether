package playback

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// blockedResolver reports a fixed set of release ids as locally blocked, the
// way the real resolver does after markBad.
type blockedResolver struct {
	core.Resolver
	blocked map[string]bool
}

func (r blockedResolver) LocalReleaseBlocked(id string) bool { return r.blocked[id] }

// A kind title whose first candidate was marked bad (for example after a
// mid-stream "article missing") must open the next candidate on the next
// press instead of failing with ErrReleaseRejected.
func TestPrepareKindSkipsLocallyBlockedRelease(t *testing.T) {
	relA := mkv("blocked-a", 200_000, 100*time.Second)
	relB := mkv("next-b", 200_000, 100*time.Second)
	h := newHarness(t, []*fakeRelease{relA, relB}, nil)
	h.m.deps.Resolver = blockedResolver{Resolver: h.resolver, blocked: map[string]bool{"blocked-a": true}}

	var seen [][]string
	in := kindCandidateInput(core.PluginKey(102), []kindCandidateSpec{
		{fake: relA, protocol: core.ProtocolUsenet},
		{fake: relB, protocol: core.ProtocolUsenet},
	}, &seen)

	ps, err := h.m.PrepareKind(context.Background(), owner, in, defaultCaps("kind-blocked"))
	if err != nil {
		t.Fatalf("PrepareKind: %v", err)
	}
	if ps.Resolution == nil || ps.Resolution.Release.ID != "next-b" {
		t.Fatalf("release = %+v, want next-b", ps.Resolution)
	}
	if len(seen) != 2 || len(seen[0]) != 0 || len(seen[1]) != 1 || seen[1][0] != "blocked-a" {
		t.Fatalf("OpenCandidate excludes = %v, want [] then [blocked-a]", seen)
	}
}

// With the blocked copy as the only candidate the open ends with "not
// available" after one retry rather than looping or reporting a rejection.
func TestPrepareKindOnlyCandidateBlockedIsNotAvailable(t *testing.T) {
	relA := mkv("blocked-a", 200_000, 100*time.Second)
	h := newHarness(t, []*fakeRelease{relA}, nil)
	h.m.deps.Resolver = blockedResolver{Resolver: h.resolver, blocked: map[string]bool{"blocked-a": true}}

	var seen [][]string
	in := kindCandidateInput(core.PluginKey(103), []kindCandidateSpec{
		{fake: relA, protocol: core.ProtocolUsenet},
	}, &seen)

	_, err := h.m.PrepareKind(context.Background(), owner, in, defaultCaps("kind-blocked-only"))
	if !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("PrepareKind error = %v, want ErrNotAvailable", err)
	}
	if len(seen) != 2 {
		t.Fatalf("OpenCandidate calls = %v, want 2 (initial and one retry)", seen)
	}
}

func TestPrepareKindDoesNotPublishUnavailableSource(t *testing.T) {
	rel := mkv("unavailable-descriptor", 200_000, 100*time.Second)
	rel.OpenErr = core.ErrSourceUnavailable
	h := newHarness(t, []*fakeRelease{rel}, nil)
	key := core.PluginKey(104)
	in := kindCandidateInput(key, []kindCandidateSpec{{fake: rel, protocol: core.ProtocolUsenet}}, nil)
	caps := defaultCaps("kind-unavailable-descriptor")
	ps, err := h.m.PrepareKind(t.Context(), owner, in, caps)
	if ps != nil || !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("unavailable source returned session=%v, err=%v", ps, err)
	}
	if _, ok := h.m.SessionForKind(owner.ID, caps.ClientID, key); ok {
		t.Fatal("unavailable source registered a live session")
	}
	rel.OpenErr = nil
	ps, err = h.m.PrepareKind(t.Context(), owner, in, caps)
	if err != nil || ps == nil || ps.Resolution.Release.ID != rel.ID {
		t.Fatalf("retry did not open the available descriptor: session=%v, err=%v", ps, err)
	}
}
