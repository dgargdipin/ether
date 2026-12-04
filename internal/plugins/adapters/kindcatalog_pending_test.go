package adapters

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/pluginitems"
)

func TestLiveSearchReportsNoPendingWithoutAnAvailableSlot(t *testing.T) {
	rec := pluginitems.KindRecord{PluginID: "fixture", KindKey: "music"}
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	c := &KindCatalog{liveSems: map[string]chan struct{}{rec.PluginID: slots}}
	ctx, pending := core.WithSearchPending(t.Context())
	if items := c.runLiveSearch(ctx, rec, "Lil Wayne", 12); len(items) != 0 {
		t.Fatalf("search with no slot returned %d items", len(items))
	}
	if pending.Pending() || len(c.liveCalls) != 0 {
		t.Fatal("unadmitted live search reported pending work")
	}
}
