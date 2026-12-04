package adapters_test

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// A deep page whose cursor was cached must not start a row early or late
// after the catalogue changes ahead of it. The level is larger than one skip
// step (5,000 rows), so the cursor is cached at the step boundary and again at
// the offset, as a viewer paging a big library would leave it.
func TestKindCatalogDeepPageAfterCatalogueChange(t *testing.T) {
	h := newKindTestHarness(t, 250*time.Millisecond, nil)
	const pluginID = "community.example.music-revision"
	installStudioManifest(t, h.mgr, map[string]any{
		"id": pluginID, "version": "1.0.0", "name": "Music Revision",
		"ether": map[string]any{
			"protocol": 1, "kind": "content", "summary": "Music revision",
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": []string{"catalog_provider"},
			"contributes": map[string]any{"mediaKinds": []any{map[string]any{
				"key": "music", "label": "Music", "media": "music",
				"library": map[string]any{"name": "Music", "card": "square"},
				"levels": []any{
					map[string]any{"key": "album", "label": "Album", "playable": true},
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
	exp := h.experienceFor(t, "jellyfin")
	viewID := strconv.Itoa(int(lib.ID))

	const total = 5600
	items := make([]core.KindItem, 0, total)
	for i := 0; i < total; i++ {
		items = append(items, core.KindItem{ID: fmt.Sprintf("alb-%05d", i), Level: "album", Title: fmt.Sprintf("Album %05d", i), Playable: true})
	}
	if _, err := h.items.KindUpsert(ctx, pluginID, "music", items); err != nil {
		t.Fatal(err)
	}

	const limit = 20
	const offset = 5100 // past the first skip step: one checkpoint at 5000, one at 5100
	q := frontend.ItemQuery{Level: "album", NoTotal: true}

	// fresh pages the catalogue from the start, with no cursor cache.
	fresh := func(at int) []core.RatingKey {
		t.Helper()
		var keys []core.RatingKey
		cursor := ""
		for len(keys) < at+limit {
			page, err := h.catalog.Browse(ctx, lib, q, cursor, 500)
			if err != nil {
				t.Fatal(err)
			}
			for _, it := range page.Items {
				keys = append(keys, it.Key)
			}
			if page.NextCursor == "" {
				break
			}
			cursor = page.NextCursor
		}
		return keys[at:min(at+limit, len(keys))]
	}
	cached := func(at int) []core.RatingKey {
		t.Helper()
		pq := q
		pq.Limit, pq.Offset = limit, at
		page, err := exp.LibraryItems(ctx, h.users[1], core.Device{}, viewID, pq)
		if err != nil {
			t.Fatal(err)
		}
		var keys []core.RatingKey
		for _, it := range page.Items {
			keys = append(keys, it.Key)
		}
		return keys
	}
	check := func(step string) {
		t.Helper()
		want := fresh(offset)
		if len(want) != limit {
			t.Fatalf("%s: fresh page has %d items, want %d", step, len(want), limit)
		}
		if got := cached(offset); !slices.Equal(got, want) {
			t.Fatalf("%s: page at %d = %v, want %v", step, offset, got, want)
		}
	}

	check("cold")
	check("warm") // served from the checkpoint cached by the cold read

	// An item that sorts first, ahead of every cached offset.
	if _, err := h.items.KindUpsert(ctx, pluginID, "music", []core.KindItem{{ID: "alb-first", Level: "album", Title: "AAA first", Playable: true}}); err != nil {
		t.Fatal(err)
	}
	check("after insert ahead")

	if err := h.items.KindDelete(ctx, pluginID, "music", []string{"alb-00003", "alb-00004"}); err != nil {
		t.Fatal(err)
	}
	check("after delete ahead")
}
