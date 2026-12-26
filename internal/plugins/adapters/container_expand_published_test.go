package adapters_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/store"
)

// #1566: sixteen album opens each waited on a refresh that added nothing,
// holding the viewer's listing slots until the client gave up. An album with
// published tracks is served at once with the same statements however large
// the library, and its refresh publishes behind the viewer. Only an album with
// nothing published waits, and it waits outside the request's admission.
func TestPublishedAlbumChildrenNeverWaitOnRefresh(t *testing.T) {
	// A cold wait ends with its first page, never with a partial one.
	defer adapters.SetFirstOpenWait(1 << 62)()
	type opened struct {
		titles     []string
		statements int64
		writes     int64
		yields     int
		pending    []string
	}
	open := func(t *testing.T, h *containerExpandHarness, album core.KindItem, onYield func()) opened {
		t.Helper()
		var yields int
		ctx := core.WithPublicationWaitScope(context.Background(), func(wait func() error) error {
			yields++
			if onYield == nil {
				// Counted and failed below, without waiting on the plugin.
				return errors.New("published album waited")
			}
			onYield()
			return wait()
		})
		ctx, pending := core.WithDetailPending(ctx, album.Key)
		ctx, stats := store.WithQueryStats(ctx)
		page, err := h.kc.Children(ctx, album.Key, false, "", 50)
		if err != nil {
			t.Fatal(err)
		}
		var titles []string
		for _, it := range page.Items {
			titles = append(titles, it.Title)
		}
		return opened{titles, stats.Queries(), stats.Writes(), yields, pending.Fields()}
	}
	scale := func(t *testing.T, albums, tracks int) (opened, opened) {
		// One instant for the whole run: a slow seed of the larger library
		// must not age out the library list the harness already read, or
		// that open alone would reload it.
		at := time.Now()
		h := newContainerExpandHarness(t, fmt.Sprintf("community.example.i1566.x%d", albums), 24, func() time.Time { return at })
		ctx := context.Background()
		seed := []core.KindItem{{ID: "ar", Level: "artist", Title: "Artist"}}
		for a := range albums {
			album := fmt.Sprintf("al%d", a)
			seed = append(seed, core.KindItem{ID: album, Level: "album", ParentID: "ar", Title: "Album " + album, Index: a + 1})
			for n := range tracks {
				seed = append(seed, core.KindItem{
					ID: fmt.Sprintf("%s-t%d", album, n), Level: "track", ParentID: album, Playable: true,
					Title: fmt.Sprintf("Track %03d", n), Index: n + 1,
				})
			}
		}
		if _, err := h.items.KindUpsert(ctx, h.plugin, "music", seed); err != nil {
			t.Fatal(err)
		}
		album := h.mustItem(t, "al0")

		var mu sync.Mutex
		var calls []string
		release := make(chan struct{})
		h.rt.routes["/ether/v1/kinds/music/expand"] = func(req plugins.Request) (plugins.Response, error) {
			var in core.KindExpandRequest
			_ = json.Unmarshal(req.Body, &in)
			mu.Lock()
			calls = append(calls, in.ParentID)
			mu.Unlock()
			<-release
			body, _ := json.Marshal(core.KindExpandResponse{Items: []core.KindItem{
				{ID: "al0-new", Level: "track", ParentID: "al0", Playable: true, Title: "Track 000 (bonus)", Index: 0},
			}})
			return plugins.Response{Status: http.StatusOK, Body: body}, nil
		}

		first := open(t, h, album, nil)
		close(release)
		key := adapters.ContainerExpandDedupKey(h.plugin, "music", album.Ref)
		if err := h.mgr.WaitForExpandJob(ctx, h.plugin, key); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(calls, []string{"al0"}) {
			t.Fatalf("expand calls = %v, want one refresh of the opened album", calls)
		}
		return first, open(t, h, album, nil)
	}

	small, smallAfter := scale(t, 5, 10)
	large, largeAfter := scale(t, 50, 100)
	for _, got := range []opened{small, large} {
		if got.yields != 0 {
			t.Fatalf("published album waited on its refresh (%d publication waits)", got.yields)
		}
		if got.writes != 0 {
			t.Fatalf("published album open wrote %d statements", got.writes)
		}
		if !slices.Equal(got.pending, []string{"children"}) {
			t.Fatalf("refresh behind the viewer not reported: pending %v", got.pending)
		}
		if len(got.titles) == 0 || got.titles[0] != "Track 000" {
			t.Fatalf("published tracks not served: %v", got.titles)
		}
	}
	if len(small.titles) != 10 || len(large.titles) != 50 {
		t.Fatalf("served %d and %d tracks, want 10 and a page of 50", len(small.titles), len(large.titles))
	}
	if small.statements != large.statements {
		t.Fatalf("album open statements grew with the library: %d at 1x, %d at 10x", small.statements, large.statements)
	}
	for _, got := range []opened{smallAfter, largeAfter} {
		if len(got.titles) == 0 || got.titles[0] != "Track 000 (bonus)" || got.yields != 0 || len(got.pending) != 0 {
			t.Fatalf("refresh did not publish for the next open: %+v", got)
		}
	}
	if smallAfter.statements != largeAfter.statements {
		t.Fatalf("current album open statements grew with the library: %d at 1x, %d at 10x", smallAfter.statements, largeAfter.statements)
	}
	t.Logf("album open statements: refreshing %d, current %d", small.statements, smallAfter.statements)

	t.Run("an album with nothing published waits outside admission", func(t *testing.T) {
		h := newContainerExpandHarness(t, "community.example.i1566.cold", 24, nil)
		if _, err := h.items.KindUpsert(context.Background(), h.plugin, "music", []core.KindItem{
			{ID: "ar", Level: "artist", Title: "Artist"},
			{ID: "cold", Level: "album", ParentID: "ar", Title: "Never Opened"},
		}); err != nil {
			t.Fatal(err)
		}
		// The plugin answers only once the request has given up its admission.
		yielded := make(chan struct{})
		h.rt.routes["/ether/v1/kinds/music/expand"] = func(plugins.Request) (plugins.Response, error) {
			<-yielded
			body, _ := json.Marshal(core.KindExpandResponse{Items: []core.KindItem{
				{ID: "cold-t1", Level: "track", ParentID: "cold", Playable: true, Title: "First Track", Index: 1},
			}})
			return plugins.Response{Status: http.StatusOK, Body: body}, nil
		}
		got := open(t, h, h.mustItem(t, "cold"), sync.OnceFunc(func() { close(yielded) }))
		if got.yields != 1 || !slices.Equal(got.titles, []string{"First Track"}) {
			t.Fatalf("cold album open: %d publication waits, tracks %v; want 1 wait and the first page", got.yields, got.titles)
		}
	})
}
