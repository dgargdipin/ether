package playback

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A frontend that polls a bounded surface prepare (Vela) gets ErrPrepareSlow
// on its Play and retries until the session exists. The start time must
// count from that first Play, not from the retry that found the session.
func TestPolledSurfacePrepareStartTimeCountsFromFirstPlay(t *testing.T) {
	const bound = 50 * time.Millisecond
	h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"})
	e := &ownedTestEngine{Engine: h.engine, openEntered: make(chan struct{}), openRelease: make(chan struct{})}
	var once bool
	unblock := func() {
		if !once {
			once = true
			close(e.openRelease)
		}
	}
	defer unblock()
	h.m.deps.Engine = e
	caps := defaultCaps("vela-browser")
	caps.Protocol = "vela"
	play := core.WithExplicitPlay(context.Background())

	type result struct {
		ps  *core.PlaySession
		err error
	}
	first := make(chan result, 1)
	go func() {
		ps, err := h.m.PrepareSurfaceWithin(play, bound, owner, movieKey, caps, "", false)
		first <- result{ps, err}
	}()
	<-e.openEntered
	if got := <-first; !errors.Is(got.err, core.ErrPrepareSlow) || got.ps != nil {
		t.Fatalf("first poll = (%v, %v), want ErrPrepareSlow", got.ps, got.err)
	}

	// The source takes 5 s to open; the client keeps polling.
	h.clock.Advance(5 * time.Second)
	unblock()
	// A non-positive wait joins the running flight until it completes.
	ps, err := h.m.PrepareSurfaceWithin(play, 0, owner, movieKey, caps, "", false)
	if err != nil || ps == nil {
		t.Fatalf("poll after open: ps=%v err=%v", ps, err)
	}
	// The broker notes the successful plan as a play request.
	h.m.NotePlayRequest(ps.ID, h.clock.Now())

	h.clock.Advance(500 * time.Millisecond)
	h.m.PlaybackProgress(owner.ID, caps.ClientID, movieKey, 0, "playing")
	got, ok := h.m.Session(ps.ID)
	if !ok || got.Experience == nil {
		t.Fatalf("session %s has no experience", ps.ID)
	}
	if e := got.Experience; !e.Pictured || e.StartTime != 5500*time.Millisecond {
		t.Fatalf("start experience = %+v, want start time 5.5s from the first Play", *e)
	}
}
