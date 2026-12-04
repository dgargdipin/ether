package adapters_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// SkipBrowse then Browse from its cursor lists the same albums as Browse at
// the same offset, and SkipBrowse builds its query like Browse does.
func TestKindCatalogSkipBrowseMatchesBrowse(t *testing.T) {
	h := newKindTestHarness(t, 250*time.Millisecond, nil)
	const pluginID = "community.example.music-skip"
	installStudioManifest(t, h.mgr, map[string]any{
		"id": pluginID, "version": "1.0.0", "name": "Music Skip",
		"ether": map[string]any{
			"protocol": 1, "kind": "content", "summary": "Music skip",
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": []string{"catalog_provider"},
			"contributes": map[string]any{"mediaKinds": []any{map[string]any{
				"key": "music", "label": "Music", "media": "music",
				"library": map[string]any{"name": "Music", "card": "square"},
				"levels": []any{
					map[string]any{"key": "album", "label": "Album", "playable": true},
					map[string]any{"key": "track", "label": "Track", "parent": "album", "playable": true},
				},
				"present": map[string]any{
					"plex":         map[string]any{"base": "artist"},
					"mediaBrowser": map[string]any{"collectionType": "music"},
				},
				"browse": map[string]any{"sorts": []string{"title"}},
				"sync":   map[string]any{"mode": "push"},
			}}},
		},
	}, nil)
	lib := pluginLibraryOf(t, h, pluginID)
	ctx := context.Background()

	var items []core.KindItem
	for i := 0; i < 60; i++ {
		items = append(items, core.KindItem{ID: fmt.Sprintf("alb-%02d", i), Level: "album", Title: fmt.Sprintf("Album %02d", i), Playable: true})
		items = append(items, core.KindItem{ID: fmt.Sprintf("track-%02d", i), ParentID: "alb-00", Level: "track", Title: fmt.Sprintf("Track %02d", i), Index: i + 1, Playable: true})
	}
	if _, err := h.items.KindUpsert(ctx, pluginID, "music", items); err != nil {
		t.Fatal(err)
	}

	q := frontend.ItemQuery{Level: "album"}
	all, err := h.catalog.Browse(ctx, lib, q, "", 60)
	if err != nil || len(all.Items) != 60 {
		t.Fatalf("browse all = %d %v", len(all.Items), err)
	}
	const n = 25
	next, skipped, ok, err := h.catalog.SkipBrowse(ctx, lib, q, "", n)
	if err != nil || !ok || skipped != n || next == "" {
		t.Fatalf("SkipBrowse = %q %d %v %v", next, skipped, ok, err)
	}
	page, err := h.catalog.Browse(ctx, lib, q, next, 10)
	if err != nil || len(page.Items) != 10 {
		t.Fatalf("page = %d %v", len(page.Items), err)
	}
	for i, it := range page.Items {
		if it.Key != all.Items[n+i].Key {
			t.Fatalf("item %d = %d, want %d", i, it.Key, all.Items[n+i].Key)
		}
	}
	if next, skipped, ok, err = h.catalog.SkipBrowse(ctx, lib, q, "", 100); err != nil || !ok || next != "" || skipped != 60 {
		t.Fatalf("past end = %q %d %v %v", next, skipped, ok, err)
	}
	// A level no query shape matches answers empty, as Browse does.
	if next, skipped, ok, err = h.catalog.SkipBrowse(ctx, lib, frontend.ItemQuery{Level: "nope"}, "", 5); err != nil || !ok || next != "" || skipped != 0 {
		t.Fatalf("unmatched = %q %d %v %v", next, skipped, ok, err)
	}

	parent := all.Items[0].Key
	childQuery := frontend.ItemQuery{Level: "track"}
	children, err := h.catalog.ChildrenQuery(ctx, parent, childQuery, "", 60)
	if err != nil || len(children.Items) != 60 {
		t.Fatalf("children = %d %v", len(children.Items), err)
	}
	next, skipped, ok, err = h.catalog.SkipChildren(ctx, parent, childQuery, "", n)
	if err != nil || !ok || skipped != n || next == "" {
		t.Fatalf("SkipChildren = %q %d %v %v", next, skipped, ok, err)
	}
	page, err = h.catalog.ChildrenQuery(ctx, parent, childQuery, next, 10)
	if err != nil || len(page.Items) != 10 {
		t.Fatalf("child page = %d %v", len(page.Items), err)
	}
	for i, it := range page.Items {
		if it.Key != children.Items[n+i].Key {
			t.Fatalf("child %d = %d, want %d", i, it.Key, children.Items[n+i].Key)
		}
	}
}
