package catalog

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestVisibilityEvidenceSharesOverlappingPageWindows(t *testing.T) {
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	first := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie}
	second := core.Title{Key: core.MovieKey(2), Type: core.TypeMovie}
	viewer := core.User{ID: 42, MaxContentRating: "PG"}
	ctx, stats := store.WithQueryStats(reqmemo.WithPageSnapshot(t.Context()))
	for _, window := range [][]core.Title{{first, second}, {first}, {second}, {first, second}} {
		copyOfViewer := viewer
		batch := c.PrepareVisibilityEvidence(ctx, &copyOfViewer, window)
		for _, title := range window {
			if fact, ok := c.visibilityEvidence(batch, title.Key); !ok || !fact.detailChecked {
				t.Fatalf("missing visibility evidence for %v", title.Key)
			}
		}
	}
	if got := stats.Queries(); got > 1 {
		t.Fatalf("overlapping page windows used %d evidence statements", got)
	}

	fresh, freshStats := store.WithQueryStats(reqmemo.With(ctx))
	c.PrepareVisibilityEvidence(fresh, &viewer, []core.Title{first})
	if freshStats.Queries() == 0 {
		t.Fatal("an independent page reused the previous page's evidence")
	}
}
