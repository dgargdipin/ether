package newznab

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A fleet search that skips an indexer whose daily quota is spent misses
// only a gap: no request was sent, and the indexer can be asked again at
// the next UTC day, so the fleet's answer stands until then.
func TestFleetSearchSpentQuotaIsGap(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	clock := &fakeClock{t: time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)}
	open, spent := newFakeIndexer(t, ""), newFakeIndexer(t, "")
	openCfg, spentCfg := testConfig(open.server.URL), testConfig(spent.server.URL)
	spentCfg.ID, spentCfg.Name = "idx2", "Spent"
	spentCfg.DailyLimit = 2 // caps + one search
	m := NewManager(db, []config.Indexer{openCfg, spentCfg}, Options{Vault: &testVault{}, Now: clock.now, SearchCacheTTL: -1})
	_, _ = m.Search(ctx, core.SearchRequest{Type: core.TypeMovie, Title: "One"})
	var spentClient *Client
	for _, cl := range m.Clients() {
		if cl.indexerID() == "idx2" {
			spentClient = cl
		}
	}
	if _, exhausted := spentClient.searchExhausted(ctx); !exhausted {
		t.Fatal("test did not spend the quota")
	}
	searches := spent.hitsFor("search") + spent.hitsFor("movie")

	searchCtx, coverage := core.WithSearchCoverage(ctx)
	results, err := m.Search(searchCtx, core.SearchRequest{Type: core.TypeMovie, Title: "The Signal", Year: 1999})
	if err != nil || len(results) == 0 {
		t.Fatalf("fleet search: results=%d err=%v", len(results), err)
	}
	if n := spent.hitsFor("search") + spent.hitsFor("movie"); n != searches {
		t.Fatalf("the spent indexer got %d more requests; want none", n-searches)
	}
	reset := time.Date(2024, 5, 2, 0, 0, 0, 0, time.UTC)
	if until, gapOnly := coverage.GapOnly(); !gapOnly || !until.Equal(reset) || !coverage.Incomplete() {
		t.Fatalf("GapOnly = %v, %v, incomplete %v; want a gap until %v", until, gapOnly, coverage.Incomplete(), reset)
	}
}

// Only a refusal without a request is a gap: a request that failed or
// timed out still leaves the fleet's answer incomplete.
func TestSearchOutcomesGapCoverage(t *testing.T) {
	until := time.Date(2024, 5, 2, 0, 0, 0, 0, time.UTC)
	gap := &searchGapError{until: until, err: fmt.Errorf("indexer %q: %w: %w", "Spent", errLocalBudget, core.ErrBudgetExhausted)}
	answered := searchOutcome{results: []core.Release{{Name: "available", Size: 10}}}
	for _, tc := range []struct {
		name     string
		outcomes []searchOutcome
		gapOnly  bool
	}{
		{"refused without a request", []searchOutcome{answered, {err: gap}}, true},
		{"refused and timed out", []searchOutcome{answered, {err: gap}, {err: context.DeadlineExceeded}}, false},
		{"request failed", []searchOutcome{answered, {err: errors.New("upstream error")}}, false},
	} {
		ctx, coverage := core.WithSearchCoverage(context.Background())
		if got, err := classifySearchOutcomes(ctx, tc.outcomes); err != nil || len(got) != 1 {
			t.Fatalf("%s: got (%d, %v), want the answered release", tc.name, len(got), err)
		}
		got, gapOnly := coverage.GapOnly()
		if !coverage.Incomplete() || gapOnly != tc.gapOnly || (gapOnly && !got.Equal(until)) {
			t.Fatalf("%s: incomplete %v, GapOnly = %v, %v; want incomplete, gap only %v", tc.name, coverage.Incomplete(), got, gapOnly, tc.gapOnly)
		}
	}
	if !errors.Is(gap, core.ErrBudgetExhausted) || !errors.Is(gap, errLocalBudget) {
		t.Fatal("a gap must keep its budget error")
	}
}
