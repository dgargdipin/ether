package config

import (
	"maps"
	"slices"
	"testing"
)

func TestSetIndexerOrderPlacesBothKinds(t *testing.T) {
	c := Config{
		Indexers: []Indexer{
			{ID: "a", Priority: 0},
			{ID: "b", Priority: 1},
			{ID: "c", Priority: 7},
			{ID: "d", Priority: 3},
		},
		PluginIndexers: []PluginIndexer{{Plugin: "gone", Priority: 0}},
	}
	if err := c.SetIndexerOrder([]string{"plugin:x", "b", "plugin:y", "a"}); err != nil {
		t.Fatal(err)
	}
	prio := map[string]int{}
	for _, ix := range c.Indexers {
		prio[ix.ID] = ix.Priority
	}
	// Listed rows take their position; d and c were left out and follow
	// in their old relative order.
	if want := map[string]int{"b": 1, "a": 3, "d": 4, "c": 5}; !maps.Equal(prio, want) {
		t.Fatalf("owner priorities = %v, want %v", prio, want)
	}
	want := []PluginIndexer{{Plugin: "x", Priority: 0}, {Plugin: "y", Priority: 2}}
	if !slices.Equal(c.PluginIndexers, want) {
		t.Fatalf("placements = %v, want %v (an unlisted plugin's placement is dropped)", c.PluginIndexers, want)
	}
	if p, ok := c.PluginIndexerPriority("y"); !ok || p != 2 {
		t.Fatalf("y = %d %v", p, ok)
	}
	if p, ok := c.PluginIndexerPriority("gone"); ok || p != UnplacedPluginPriority {
		t.Fatalf("gone = %d %v, want unplaced", p, ok)
	}
}

func TestSetIndexerOrderRejectsBadListsWithoutChanges(t *testing.T) {
	for _, order := range [][]string{
		{"a", "a"},
		{"a", "nope"},
		{"a", "plugin:"},
		{"plugin:x", "plugin:x"},
	} {
		c := Config{Indexers: []Indexer{{ID: "a", Priority: 4}}, PluginIndexers: []PluginIndexer{{Plugin: "x", Priority: 9}}}
		if err := c.SetIndexerOrder(order); err == nil {
			t.Fatalf("order %v accepted", order)
		}
		if c.Indexers[0].Priority != 4 || len(c.PluginIndexers) != 1 || c.PluginIndexers[0].Priority != 9 {
			t.Fatalf("order %v changed the config: %+v", order, c)
		}
	}
}
