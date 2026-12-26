package personalize

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPreviewHomeDoesNotReinjectRemovedContinueWatching(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	u := core.User{ID: 1}

	// Build a taste model with completed plays first so the cached model has no
	// Continue Watching row, then add an in-progress title to exercise the
	// synthetic home.continue fallback in PreviewHome.
	day := func(d int) time.Time { return testNow.AddDate(0, 0, -d) }
	for i := 1; i <= 5; i++ {
		h.finish(u.ID, movieKey(0, i), day(i+1))
	}
	h.e.syncEvents(ctx)
	h.rebuild(u)
	h.start(u.ID, movieKey(0, 10), 0.4, testNow.Add(-time.Hour))

	hc := hubContext(testNow, core.DeviceTV)

	// Unsaved default Home page still includes Continue Watching at #1.
	defaultPreview, err := h.e.PreviewHome(ctx, &u, hc, "", 12)
	if err != nil {
		t.Fatalf("default PreviewHome: %v", err)
	}
	var defaultVisible []core.HomeRow
	for _, r := range defaultPreview.Rows {
		if !r.Hidden {
			defaultVisible = append(defaultVisible, r)
		}
	}
	if len(defaultVisible) == 0 || defaultVisible[0].HubID != "home.continue" || defaultVisible[0].Kind != KindContinue {
		t.Fatalf("unsaved default Home preview should lead with home.continue, got %+v", defaultVisible)
	}

	// Save a Personalized Home page that omits KindContinue.
	page := rpage(core.PageHome,
		prow(KindPickedByEther, core.PlacementAuto, 0),
		prow(KindTrending, core.PlacementAuto, 0),
	)
	page.ListOrder = true
	mustSavePage(t, h.e, page)

	// PreviewHome must not re-inject home.continue (before or after a model rebuild).
	for _, phase := range []string{"before_rebuild", "after_rebuild"} {
		if phase == "after_rebuild" {
			h.rebuild(u)
		}
		savedPreview, err := h.e.PreviewHome(ctx, &u, hc, "", 12)
		if err != nil {
			t.Fatalf("%s PreviewHome: %v", phase, err)
		}
		var visibleCount int
		for _, r := range savedPreview.Rows {
			if r.HubID == "home.continue" || r.Kind == KindContinue {
				t.Fatalf("%s: removed Continue Watching reappeared in Home preview: %+v", phase, r)
			}
			if !r.Hidden {
				visibleCount++
			}
		}
		if visibleCount == 0 {
			t.Fatalf("%s: expected non-empty visible rows on saved Home page", phase)
		}
	}
}
