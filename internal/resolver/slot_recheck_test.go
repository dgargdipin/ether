package resolver

import (
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func slotPrep(t *testing.T) *searchPreparation {
	t.Helper()
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	p := &searchPreparation{ctx: t.Context(), svc: s, started: time.Now(),
		byID: map[string]*candidateCheck{}, byIdentity: map[string]*candidateCheck{},
		identities: map[string]bool{}, releases: map[string]core.Release{}}
	t.Cleanup(p.close)
	return p
}

// When arriving rows move a picked version's offer to another release, that
// release is checked too, a bounded number of times, and Play starts only
// on a passed check of the release the offer names now.
func TestSlotRecheckFollowsChangedOffer(t *testing.T) {
	p := slotPrep(t)
	releases := []core.Release{
		rel("first", "The.Signal.1999.2160p.BluRay.x265-FIRST", 20000),
		rel("second", "The.Signal.1999.2160p.BluRay.x265-SECOND", 19000),
		rel("third", "The.Signal.1999.2160p.BluRay.x265-THIRD", 18000),
		rel("fourth", "The.Signal.1999.2160p.BluRay.x265-FOURTH", 17000),
	}
	offer := 0
	p.slotOffer = func([]core.Release) (core.Release, bool) { return releases[offer], true }
	p.mu.Lock()
	defer p.mu.Unlock()

	p.startSlotCheckLocked(releases[:1])
	if p.slotID != "first" || p.slotRechecks != 0 || p.slotCheck == nil {
		t.Fatalf("first check: slot %q, rechecks %d", p.slotID, p.slotRechecks)
	}
	// The same offer from more rows keeps its check.
	firstCheck := p.slotCheck
	p.startSlotCheckLocked(releases[:2])
	if p.slotCheck != firstCheck || p.slotRechecks != 0 {
		t.Fatal("an unchanged offer was checked again")
	}
	for i, want := range []string{"second", "third"} {
		offer = i + 1
		p.startSlotCheckLocked(releases[:i+2])
		if p.slotID != want || p.offerID != want || p.slotRechecks != i+1 || len(p.slotResults) != i+2 {
			t.Fatalf("recheck %d: slot %q, offer %q, rechecks %d", i+1, p.slotID, p.offerID, p.slotRechecks)
		}
	}
	// Past the bound the offer still moves, but nothing new is checked,
	// and the earlier release's check does not start Play.
	offer = 3
	p.startSlotCheckLocked(releases)
	if p.slotID != "third" || p.offerID != "fourth" || p.slotRechecks != maxSlotRechecks {
		t.Fatalf("past the bound: slot %q, offer %q, rechecks %d", p.slotID, p.offerID, p.slotRechecks)
	}
	if len(p.byID) != 3 {
		t.Fatalf("%d checks started, want 3", len(p.byID))
	}
	p.slotCheck = &candidateCheck{done: closedDone, result: validation{healthy: true}}
	if got := p.slotCheckedLocked(); got != nil {
		t.Fatal("a check of an earlier offer started Play")
	}
	// Back on the checked release, the passed check starts Play.
	offer = 2
	p.startSlotCheckLocked(releases[:3])
	if got := p.slotCheckedLocked(); len(got) != 3 {
		t.Fatalf("passed check of the current offer handed off %d rows", len(got))
	}
}

// A failed check is not repeated for the same offer; a new offer is checked.
func TestSlotRecheckAfterFailedOffer(t *testing.T) {
	p := slotPrep(t)
	first := rel("first", "The.Signal.1999.2160p.BluRay.x265-FIRST", 20000)
	second := rel("second", "The.Signal.1999.2160p.BluRay.x265-SECOND", 19000)
	offer := first
	p.slotOffer = func([]core.Release) (core.Release, bool) { return offer, true }
	p.mu.Lock()
	defer p.mu.Unlock()
	p.slotCheck = &candidateCheck{done: closedDone, result: validation{healthy: false}}
	p.slotResults = []core.Release{first}
	p.slotID, p.offerID = first.ID, first.ID
	if got := p.slotCheckedLocked(); got != nil || !p.slotGaveUp {
		t.Fatalf("failed slot check handed off %v (gave up %v)", got, p.slotGaveUp)
	}
	p.startSlotCheckLocked([]core.Release{first})
	if p.slotCheck != nil || p.slotRechecks != 0 {
		t.Fatal("the failed offer was checked again")
	}
	offer = second
	p.startSlotCheckLocked([]core.Release{first, second})
	if p.slotCheck == nil || p.slotID != "second" || p.slotGaveUp || p.slotRechecks != 1 {
		t.Fatalf("new offer: slot %q, gave up %v, rechecks %d", p.slotID, p.slotGaveUp, p.slotRechecks)
	}
}

// Offers changing while readers poll stay race-free.
func TestSlotRecheckConcurrent(t *testing.T) {
	p := slotPrep(t)
	releases := []core.Release{
		rel("first", "The.Signal.1999.2160p.BluRay.x265-FIRST", 20000),
		rel("second", "The.Signal.1999.2160p.BluRay.x265-SECOND", 19000),
		rel("third", "The.Signal.1999.2160p.BluRay.x265-THIRD", 18000),
	}
	var offer int
	p.slotOffer = func([]core.Release) (core.Release, bool) { return releases[offer%len(releases)], true }
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				p.mu.Lock()
				offer++ // under p.mu, as slotOffer runs
				p.startSlotCheckLocked(releases)
				_ = p.slotCheckedLocked()
				p.mu.Unlock()
			}
		}()
	}
	wg.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.slotRechecks > maxSlotRechecks {
		t.Fatalf("%d rechecks, bound %d", p.slotRechecks, maxSlotRechecks)
	}
}
