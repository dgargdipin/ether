package personalize

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestSeasonalSlotOmittedOutsideHoliday(t *testing.T) {
	h := newHarness(t, nil)
	user := &core.User{ID: 1}
	plan := compilePage(core.RowPage{Key: core.PageHome, ListOrder: true, Rows: []core.Row{{
		ID: "rseasonal",
		Source: core.RowSource{
			Kind: core.RowSourceSeasonal, Seasonal: core.DefaultSeasonal("CA"),
		},
		Placement: core.RowPlacement{Mode: core.PlacementAuto},
	}}}, true, user.ID, nil)
	hc := core.NewHubContext(time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC), "", "", "")
	r := plan.byRow["rseasonal"]
	if r.active(user.ID, hc) || r.seasonalCollectionAt(user.ID, hc) != "" {
		t.Fatal("Seasonal was eligible for the page and a collection fetch outside its window")
	}
	if rows := h.e.pageRows(context.Background(), plan, emptyModel(), nil, user, ""); len(rows) != 0 {
		t.Fatalf("Seasonal produced %d rows outside its window", len(rows))
	}
}
