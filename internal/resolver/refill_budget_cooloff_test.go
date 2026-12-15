package resolver

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestRefillAndSpeculativeSearchPauseAcrossTitlesWhenBudgetExhausted(t *testing.T) {
	t.Parallel()
	clock := &fakeClock{t: time.Now()}
	idx := &refillIndexer{
		started: make(chan refillSearch, 8),
		err:     core.ErrBudgetExhausted,
	}
	s := New(idx, nil, nil, testCfg(), Options{Now: clock.now})
	defer s.Close()

	// Plugin keys must never enter built-in search cache refill.
	pluginTitle := &core.Title{
		Key:   core.PluginKey(9001),
		Type:  core.TypeMovie,
		Title: "Plugin Album",
		Year:  2024,
	}
	if s.RefillSearchCache(pluginTitle) != nil || idx.searches.Load() != 0 {
		t.Fatalf("plugin title triggered built-in refill: searches=%d", idx.searches.Load())
	}

	t1 := matrixTitle()
	detailCtx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposeDetail)
	if _, _, err := s.searchCached(detailCtx, searchRequestFor(t1), true); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("explicit detail search err = %v, want ErrBudgetExhausted", err)
	}
	<-idx.started

	t2 := *t1
	t2.Key = core.MovieKey(604)
	t2.Title = "The Matrix Reloaded"
	t2.Year = 2003
	t2.IDs.TMDB = 604
	if _, _, err := s.searchCached(detailCtx, searchRequestFor(&t2), true); !errors.Is(err, errSpeculativePaused) {
		t.Fatalf("detail search during cooloff err = %v, want %v", err, errSpeculativePaused)
	}
	if got := idx.searches.Load(); got != 1 {
		t.Fatalf("detail search during cooloff hit indexer (%d searches)", got)
	}

	// Foreground playback is NEVER blocked by the speculative cooloff.
	playCtx := core.WithIndexerPurpose(context.Background(), core.IndexerPurposePlayback)
	if _, _, err := s.searchCached(playCtx, searchRequestFor(&t2), false); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("actual indexer refusal = %v, want ErrBudgetExhausted", err)
	}
	<-idx.started
	if got := idx.searches.Load(); got != 2 {
		t.Fatalf("foreground playback did not reach indexer during speculative cooloff: searches=%d", got)
	}

	// Once the detail allowance cooloff elapses, explicit searches resume.
	clock.add(detailBudgetRetry)
	if _, _, err := s.searchCached(detailCtx, searchRequestFor(&t2), true); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("explicit detail search after cooloff err = %v, want ErrBudgetExhausted", err)
	}
	<-idx.started
	if got := idx.searches.Load(); got != 3 {
		t.Fatalf("after cooloff searches = %d, want 3", got)
	}
}
