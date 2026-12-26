package playback

import (
	"testing"
	"time"
)

func TestSwitchOffTitleReleaseOnlyMovesMatchingTitle(t *testing.T) {
	h := newHarness(t, []*fakeRelease{
		mkv("A", 200_000, time.Minute),
		mkv("B", 200_000, time.Minute),
	}, []string{"A", "B"})
	blocked := h.prepare(owner, movieKey, "blocked-title")
	other := h.prepare(owner, movie2, "other-title")
	for _, session := range []string{blocked.ID, other.ID} {
		state, ok := h.m.Session(session)
		if !ok || state.Resolution == nil || state.Resolution.Release.ID != "A" {
			t.Fatalf("session %s did not start on release A", session)
		}
	}

	h.m.SwitchOffTitleRelease(t.Context(), movieKey, "A")

	state, ok := h.m.Session(blocked.ID)
	if !ok || state.Resolution == nil || state.Resolution.Release.ID != "B" || state.Failovers != 1 {
		t.Fatalf("blocked title did not switch to release B: %+v", state)
	}
	state, ok = h.m.Session(other.ID)
	if !ok || state.Resolution == nil || state.Resolution.Release.ID != "A" || state.Failovers != 0 {
		t.Fatalf("other title did not stay on release A: %+v", state)
	}
}
