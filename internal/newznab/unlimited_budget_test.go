package newznab

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestUnlimitedDailyLimitBypassesAssumedBudgetAndSpeculativeShare(t *testing.T) {
	db := store.OpenTest(t)
	m := NewManager(db, []config.Indexer{{
		ID:                  "unlimited-ix",
		Name:                "DrunkenSlug",
		URL:                 "https://indexer.example",
		APIKey:              "key",
		Enabled:             true,
		DailyLimit:          0,
		UnlimitedDailyLimit: true,
	}}, Options{})
	c := m.clients[0]

	// Even when the indexer reports apilimits in XML, UnlimitedDailyLimit
	// ignores the hit cap and exposes Unlimited in FeedSources, Remaining, and Usage.
	c.noteAPILimit(context.Background(), []byte(`<newznab:apilimits apimax="200" grabmax="10"/>`))
	if got := c.DailyAPILimit(); got != 0 {
		t.Fatalf("DailyAPILimit() = %d, want 0", got)
	}
	feeds := m.FeedSources()
	if len(feeds) != 1 || !feeds[0].UnlimitedDailyLimit || feeds[0].DailyFeedLimit != 0 || feeds[0].DailyLimit != 0 {
		t.Fatalf("FeedSources() = %+v", feeds)
	}

	// Spend past AssumedDailyLimit (1000) in both warmup and background feed
	// contexts: an explicitly unlimited indexer must not be throttled by
	// AssumedDailyLimit, maxDailyFeedHits, or ErrSpeculativeShare.
	warmupCtx := core.WithUnattendedSearch(core.WithIndexerPurpose(context.Background(), core.IndexerPurposeWarmup))
	feedCtx := core.WithUnattendedSearch(core.WithIndexerPurpose(context.Background(), core.IndexerPurposeFeed))

	for i := 0; i < config.AssumedDailyLimit+50; i++ {
		if err := c.reserve(warmupCtx, "hit"); err != nil {
			t.Fatalf("warmup reserve %d failed on unlimited indexer: %v", i, err)
		}
		if err := c.reserve(feedCtx, "hit"); err != nil {
			t.Fatalf("background feed reserve %d failed on unlimited indexer: %v", i, err)
		}
	}

	rem, err := c.Remaining(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !rem.UnlimitedDailyLimit || rem.HitsRemaining != -1 || rem.HitsLimit != 0 || rem.HitsUsed != 2*(config.AssumedDailyLimit+50) {
		t.Fatalf("Remaining = %+v", rem)
	}

	usage, err := m.Usage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(usage.Indexers) != 1 || !usage.Indexers[0].UnlimitedDailyLimit || usage.Indexers[0].DailyLimit != 0 || usage.Indexers[0].Today.Hits != int64(rem.HitsUsed) {
		t.Fatalf("Usage = %+v", usage.Indexers)
	}

	// HTTP 429 Retry-After pauses are still honoured.
	_ = c.recordRateLimit(context.Background(), "60", &APIError{Code: 429})
	if err := c.reserve(context.Background(), "hit"); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("reserve during Retry-After = %v, want ErrBudgetExhausted", err)
	}
}
