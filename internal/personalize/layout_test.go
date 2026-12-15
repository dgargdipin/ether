package personalize

import (
	"math"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPlacePinned(t *testing.T) {
	got := placePinned([]string{"a", "b", "c"}, []string{"z@9", "x@0", "y@2"}, func(s string) int {
		switch s {
		case "x@0":
			return 0
		case "y@2":
			return 2
		}
		return 9
	})
	want := []string{"x@0", "a", "y@2", "b", "c", "z@9"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("placePinned = %v, want %v", got, want)
		}
	}
}

func TestApplyViewerListPositionsKeepsProjectionGroups(t *testing.T) {
	pin := func(pos int) *core.RowPlacement {
		return &core.RowPlacement{Mode: core.PlacementPinned, Position: pos, Audience: core.Audience{Mode: core.AudienceEveryone}}
	}
	t.Run("pinning multi-projection row to top preserves order and slot", func(t *testing.T) {
		rows := []core.HomeRow{
			{HubID: "home.trending", RowID: "rA", Slot: 1},
			{HubID: "home.recent", ProjectionID: "home.recent@1", RowID: "rB", Slot: 2},
			{HubID: "home.recent", ProjectionID: "home.recent@2", RowID: "rB", Slot: 2},
		}
		got := applyViewerListPositions(rows, &core.PageVariant{
			Viewer: 1,
			Rows:   []core.RowOverride{{Row: "rB", Placement: pin(1)}},
		})
		ids := []string{listRowIdentity(got[0]), listRowIdentity(got[1]), listRowIdentity(got[2])}
		slots := []int{got[0].Slot, got[1].Slot, got[2].Slot}
		if !slices.Equal(ids, []string{"home.recent@1", "home.recent@2", "home.trending"}) {
			t.Fatalf("order = %v, want [home.recent@1 home.recent@2 home.trending]", ids)
		}
		if !slices.Equal(slots, []int{1, 1, 2}) {
			t.Fatalf("slots = %v, want [1 1 2]", slots)
		}
	})

	t.Run("pinning after multi-projection row keeps group intact and slots monotonic", func(t *testing.T) {
		rows := []core.HomeRow{
			{HubID: "home.recent", ProjectionID: "home.recent@1", RowID: "r1", Slot: 1},
			{HubID: "home.recent", ProjectionID: "home.recent@2", RowID: "r1", Slot: 1},
			{HubID: "home.trending", RowID: "r2", Slot: 2},
			{HubID: "home.popular", RowID: "r3", Slot: 3},
		}
		got := applyViewerListPositions(rows, &core.PageVariant{
			Viewer: 1,
			Rows:   []core.RowOverride{{Row: "r3", Placement: pin(2)}},
		})
		ids := []string{listRowIdentity(got[0]), listRowIdentity(got[1]), listRowIdentity(got[2]), listRowIdentity(got[3])}
		slots := []int{got[0].Slot, got[1].Slot, got[2].Slot, got[3].Slot}
		if !slices.Equal(ids, []string{"home.recent@1", "home.recent@2", "home.popular", "home.trending"}) {
			t.Fatalf("order = %v, want [home.recent@1 home.recent@2 home.popular home.trending]", ids)
		}
		if !slices.Equal(slots, []int{1, 1, 2, 3}) {
			t.Fatalf("slots = %v, want [1 1 2 3]", slots)
		}
	})

	t.Run("pinning multi-projection row by hub preserves projection order", func(t *testing.T) {
		rows := []core.HomeRow{
			{HubID: "home.trending", RowID: "rA", Slot: 1},
			{HubID: "home.recent", ProjectionID: "home.recent@1", RowID: "rB", Slot: 2},
			{HubID: "home.recent", ProjectionID: "home.recent@2", RowID: "rB", Slot: 2},
		}
		got := applyViewerListPositions(rows, &core.PageVariant{
			Viewer: 1,
			Rows:   []core.RowOverride{{Hub: "home.recent", Placement: pin(1)}},
		})
		ids := []string{listRowIdentity(got[0]), listRowIdentity(got[1]), listRowIdentity(got[2])}
		slots := []int{got[0].Slot, got[1].Slot, got[2].Slot}
		if !slices.Equal(ids, []string{"home.recent@1", "home.recent@2", "home.trending"}) {
			t.Fatalf("order = %v, want [home.recent@1 home.recent@2 home.trending]", ids)
		}
		if !slices.Equal(slots, []int{1, 1, 2}) {
			t.Fatalf("slots = %v, want [1 1 2]", slots)
		}
	})

	t.Run("separate projected producers under one rule get distinct slots", func(t *testing.T) {
		page := core.RowPage{
			Key:       core.PageHome,
			ListOrder: true,
			Rows: []core.Row{
				{ID: "because", Source: core.RowSource{Kind: KindBecause}, Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: core.Audience{Mode: core.AudienceEveryone}}},
			},
		}
		pl := compilePage(page, false, 1, nil)
		rows := []core.HomeRow{
			{HubID: "home.because.1", ProjectionID: "home.because.1@1", Kind: KindBecause, Hub: core.Hub{ItemCount: 1}},
			{HubID: "home.because.2", ProjectionID: "home.because.2@1", Kind: KindBecause, Hub: core.Hub{ItemCount: 1}},
			{HubID: "home.because.1", ProjectionID: "home.because.1@2", Kind: KindBecause, Hub: core.Hub{ItemCount: 1}},
			{HubID: "home.because.2", ProjectionID: "home.because.2@2", Kind: KindBecause, Hub: core.Hub{ItemCount: 1}},
		}
		got := arrangeListRows(rows, pl, 1, core.HubContext{}, nil, nil)
		slots := map[string]int{}
		for _, r := range got {
			slots[r.ProjectionID] = r.Slot
		}
		if slots["home.because.1@1"] != 1 || slots["home.because.1@2"] != 1 || slots["home.because.2@1"] != 2 || slots["home.because.2@2"] != 2 {
			t.Fatalf("slots = %v, want producer 1 on slot 1 and producer 2 on slot 2", slots)
		}
	})
}

func TestBanditPosterior(t *testing.T) {
	// No evidence: the hand-set prior.
	mean, _ := rowRate(0.1, arm{}, arm{}, 0, nil)
	if !approx(mean, 0.1, 1e-9) {
		t.Fatalf("prior mean = %v", mean)
	}
	// Server-wide evidence moves the estimate for everyone…
	globalGood := arm{shows: 300, reward: 90}
	mean, _ = rowRate(0.1, globalGood, arm{}, 0, nil)
	if mean < 0.25 {
		t.Fatalf("global evidence ignored: %v", mean)
	}
	// …and a viewer's own evidence moves theirs further.
	userBad := arm{shows: 200, reward: 0}
	meanBad, _ := rowRate(0.1, globalGood, userBad, 0, nil)
	if meanBad > 0.1 {
		t.Fatalf("viewer who never plays this row still rated %v", meanBad)
	}
	// Thompson samples are deterministic per seed and spread around the mean.
	_, s1 := rowRate(0.1, arm{}, arm{}, 1, seeded("u", 1, "day", 20261014))
	_, s2 := rowRate(0.1, arm{}, arm{}, 1, seeded("u", 1, "day", 20261014))
	if s1 != s2 {
		t.Fatal("same seed, different sample")
	}
	sum, sumSq, n := 0.0, 0.0, 2000
	for i := 0; i < n; i++ {
		_, s := rowRate(0.1, arm{}, arm{}, 1, seeded("u", i))
		sum += s
		sumSq += s * s
	}
	m := sum / float64(n)
	sd := math.Sqrt(sumSq/float64(n) - m*m)
	if !approx(m, 0.1, 0.01) || sd < 0.02 || sd > 0.08 {
		t.Fatalf("sample mean %v sd %v", m, sd)
	}
	// More evidence, less exploration.
	sumSq, sum = 0, 0
	for i := 0; i < n; i++ {
		_, s := rowRate(0.1, arm{}, arm{shows: 2000, reward: 200}, 1, seeded("v", i))
		sum += s
		sumSq += s * s
	}
	m2 := sum / float64(n)
	sd2 := math.Sqrt(sumSq/float64(n) - m2*m2)
	if sd2 >= sd/2 {
		t.Fatalf("evidence should shrink exploration: sd %v vs %v", sd2, sd)
	}
}
