package adapters

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestLiveSearchReportsNoPendingWithoutAnAvailableSlot(t *testing.T) {
	rec := pluginitems.KindRecord{PluginID: "fixture", KindKey: "music"}
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	c := &KindCatalog{mgr: &plugins.Manager{}, liveSems: map[string]chan struct{}{rec.PluginID: slots}}
	ctx, pending := core.WithSearchPending(t.Context())
	if refs := c.runLiveSearch(ctx, rec, pluginitems.SearchQuery{Query: "Lil Wayne", Limit: 12}); len(refs) != 0 {
		t.Fatalf("search with no slot returned %d items", len(refs))
	}
	if pending.Pending() || len(c.liveCalls) != 0 {
		t.Fatal("unadmitted live search reported pending work")
	}
}
