package playback

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type askedHLS struct {
	core.HLSSession
	asked *int
}

func (h askedHLS) LastAccess() time.Time { return time.Time{} }
func (h askedHLS) EncoderStatus() *core.EncoderStatus {
	*h.asked++
	return nil
}
func (h askedHLS) RecoveryBuffer() core.RecoveryBuffer {
	*h.asked++
	return core.RecoveryBuffer{}
}

// Pages see every viewer's sessions without asking an encoder, whose answer
// can wait for a Play that is stuck.
func TestOpenSessionsAskNoEncoder(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute), mkv("B", 100_000, time.Minute)}, []string{"A", "B"})
	h.prepare(owner, movieKey, "one")
	h.prepare(friend, movie2, "two")
	asked := 0
	lookup := h.m.deps.HLSLookup
	h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return askedHLS{asked: &asked}, true }
	defer func() { h.m.deps.HLSLookup = lookup }()
	full := h.m.Sessions()
	if asked == 0 {
		t.Fatal("the full list asked no encoder")
	}
	asked = 0
	open := h.m.OpenSessions()
	if asked != 0 {
		t.Errorf("asked an encoder %d times, want 0", asked)
	}
	if len(open) != 2 || len(full) != 2 {
		t.Fatalf("%d and %d sessions, want 2", len(open), len(full))
	}
	for i, s := range open {
		if f := full[i]; s.ID != f.ID || s.UserID != f.UserID || s.Key != f.Key || s.PreparedOnly != f.PreparedOnly || core.SessionVisible(s) != core.SessionVisible(f) {
			t.Errorf("session %d differs: %+v, %+v", i, s, f)
		}
	}
}
