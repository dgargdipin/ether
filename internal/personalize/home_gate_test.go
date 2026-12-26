package personalize

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
)

type countingEtherCollections struct {
	collections.Service
	calls int
}

func (c *countingEtherCollections) EtherRowSpec(context.Context, string) *core.CollectionSpec {
	c.calls++
	return nil
}

func TestHomeRowGateUsesCachedHomeLayoutWithoutQueries(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()

	var libCalls, surfaceCalls int
	cs := &countingEtherCollections{}
	h.e.opts.PageLibraries = func(context.Context) []core.PageLibrary {
		libCalls++
		return nil
	}
	h.e.opts.Surfaces = func(context.Context) []core.SurfaceInfo {
		surfaceCalls++
		return nil
	}
	h.e.opts.Collections = cs

	hc := hubContext(testNow, core.DeviceTV)
	u1, u2 := &core.User{ID: 1}, &core.User{ID: 2}

	assertNoLookups := func(phase string) {
		t.Helper()
		if libCalls != 0 || surfaceCalls != 0 || cs.calls != 0 {
			t.Fatalf("%s: unexpected lookups: pageLibraries=%d surfaces=%d etherSpecs=%d",
				phase, libCalls, surfaceCalls, cs.calls)
		}
	}

	// Unsaved default Home page.
	if !h.e.HomeRowEnabled(ctx, u1, hc, "home.continue") {
		t.Fatal("default Home should enable home.continue")
	}
	if !h.e.HomeRowEnabled(ctx, u1, hc, "live") {
		t.Fatal("default Home should enable live")
	}
	if pos := h.e.HomeRowPinnedPosition(ctx, u1, hc, "home.continue"); pos != 0 {
		t.Fatalf("unsaved Home pinned position = %d, want 0", pos)
	}
	assertNoLookups("unsaved")

	// Saved Home page with viewer override (hidden for u1, pinned #3 for u2).
	doc := rpage(core.PageHome, prow(KindContinue, core.PlacementAuto, 0))
	viewerOverride(&doc, u1.ID, doc.Rows[0].ID, core.PlacementHide, 0)
	viewerOverride(&doc, u2.ID, doc.Rows[0].ID, core.PlacementPinned, 3)
	mustSavePage(t, h.e, doc)
	libCalls, surfaceCalls, cs.calls = 0, 0, 0

	if h.e.HomeRowEnabled(ctx, u1, hc, "home.continue") {
		t.Fatal("viewer 1 override hide should disable home.continue")
	}
	if !h.e.HomeRowEnabled(ctx, u2, hc, "home.continue") {
		t.Fatal("viewer 2 override pin should enable home.continue")
	}
	if pos := h.e.HomeRowPinnedPosition(ctx, u1, hc, "home.continue"); pos != 0 {
		t.Fatalf("viewer 1 hidden pinned position = %d, want 0", pos)
	}
	if pos := h.e.HomeRowPinnedPosition(ctx, u2, hc, "home.continue"); pos != 3 {
		t.Fatalf("viewer 2 pinned position = %d, want 3", pos)
	}
	assertNoLookups("saved-override")

	// Saved Home page with Continue Watching removed.
	removed := rpage(core.PageHome, prow(KindTrending, core.PlacementAuto, 0))
	removed.Revision = h.e.pages[core.PageHome].Revision
	mustSavePage(t, h.e, removed)
	libCalls, surfaceCalls, cs.calls = 0, 0, 0

	if h.e.HomeRowEnabled(ctx, u1, hc, "home.continue") {
		t.Fatal("removed home.continue should be disabled")
	}
	if pos := h.e.HomeRowPinnedPosition(ctx, u1, hc, "home.continue"); pos != 0 {
		t.Fatalf("removed home.continue pinned position = %d, want 0", pos)
	}
	assertNoLookups("saved-removed")
}
