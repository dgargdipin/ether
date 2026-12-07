package app

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPluginActivityUsesLatestAndStableOrder(t *testing.T) {
	first := core.NewItemRef("org.example.content", "media", "first")
	second := core.NewItemRef("org.example.content", "media", "second")
	third := core.NewItemRef("org.example.content", "media", "third")
	restricted := core.NewItemRef("org.other.content", "media", "fourth")
	at := time.Unix(100, 0)
	got := orderPluginActivity(first.Plugin(), map[core.ItemRef]time.Time{
		first: at, third: at.Add(time.Second),
	}, map[core.ItemRef]time.Time{
		first: at.Add(time.Second), second: at, third: at, restricted: at.Add(time.Hour),
	})
	if len(got) != 3 || got[0].ref != first || got[1].ref != third || got[2].ref != second {
		t.Fatalf("activity order = %+v", got)
	}
}
