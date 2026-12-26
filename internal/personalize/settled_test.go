package personalize

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestOnlyWhatCanWaitWaitsForTheStartToSettle(t *testing.T) {
	h := newHarness(t, nil)
	h.users.users = []core.User{{ID: 7}, {ID: 100}, {ID: 101}}
	opts := h.e.opts
	settled := make(chan struct{})
	opts.Settled = settled
	e, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	const viewerID = 7
	built := func(f *flight) bool {
		select {
		case <-f.done:
			return true
		default:
			return false
		}
	}
	// A viewer without a model needs one for a complete Home.
	first := e.ensureModel(viewerID)
	<-first.done
	if first.err != nil {
		t.Fatal(first.err)
	}
	// Rebuilding it can wait.
	again := e.ensureModel(viewerID)
	for i := range 2 { // a later build passes the held one in the queue
		other := e.ensureModel(int64(100 + i))
		<-other.done
	}
	if built(again) {
		t.Fatal("a stored model was rebuilt before the start settled")
	}
	// Unless somebody waits for it.
	e.waitForModel(viewerID, again)
	<-again.done
	if again.err != nil {
		t.Fatal(again.err)
	}
	// Nor does a viewer's correction wait.
	corrected := e.ensureModel(viewerID)
	if e.queueModel(viewerID, true, true, true, opts.Now()) != corrected {
		t.Fatal("the correction did not join the waiting rebuild")
	}
	<-corrected.done
	if corrected.err != nil {
		t.Fatal(corrected.err)
	}
	// A stored model that is not in memory yet is held back as well.
	e.mu.Lock()
	delete(e.models, viewerID)
	e.mu.Unlock()
	held := e.ensureModel(viewerID)
	for i := range 2 {
		other := e.ensureModel(int64(100 + i))
		e.waitForModel(int64(100+i), other)
		<-other.done
	}
	if built(held) {
		t.Fatal("a stored model was rebuilt before the start settled")
	}
	close(settled)
	<-held.done
	if held.err != nil {
		t.Fatal(held.err)
	}
	if err := e.Rebuild(t.Context(), &core.User{ID: viewerID}); err != nil {
		t.Fatal(err)
	}
}
