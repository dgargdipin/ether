package newznab

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Background title checks can reuse a Play result. A cold check sends
// no requests and cannot establish a miss for the next viewer.
func TestBackgroundSearchOnlyReusesCachedAnswers(t *testing.T) {
	f := newFakeIndexer(t, "emptyimdb")
	c := New(testConfig(f.server.URL), nil, Options{})
	req := core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093", TMDB: 603}, Title: "The Signal", Year: 1999}
	requests := func() int { return f.hitsFor("caps") + f.hitsFor("movie") + f.hitsFor("search") }
	warm, _ := core.WithSpeculative(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeWarmup))
	background := []context.Context{
		warm,
		core.WithBackgroundBudget(t.Context(), nopIndexerBudget),
		core.WithBackgroundAnalysis(t.Context()),
		core.WithIndexerPurpose(t.Context(), core.IndexerPurposeAvailability),
	}
	for _, ctx := range background {
		if res, err := c.Search(ctx, req); !errors.Is(err, core.ErrForegroundOnly) || len(res) != 0 || requests() != 0 {
			t.Fatalf("cold background: results=%d err=%v requests=%d", len(res), err, requests())
		}
	}
	play := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	if res, err := c.Search(play, req); err != nil || len(res) != 2 {
		t.Fatalf("play results=%d err=%v", len(res), err)
	}
	played := requests()
	for _, ctx := range background {
		if res, err := c.Search(ctx, req); err != nil || len(res) != 2 || requests() != played {
			t.Fatalf("background reuse: results=%d err=%v requests=%d, want %d", len(res), err, requests(), played)
		}
	}
}
