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

func TestSearchErrorClassification(t *testing.T) {
	budget := fmt.Errorf("budget: %w", core.ErrBudgetExhausted)
	foreground := fmt.Errorf("foreground: %w", core.ErrForegroundOnly)
	unsupported := fmt.Errorf("category capability: %w", ErrCategoryUnsupported)
	release := core.Release{Name: "available", Size: 10}
	tests := []struct {
		name      string
		slots     []searchOutcome
		want      error
		wantCount int
	}{
		{"empty success then budget", []searchOutcome{{}, {err: budget}}, core.ErrSourceUnavailable, 0},
		{"budget then empty success", []searchOutcome{{err: budget}, {}}, core.ErrSourceUnavailable, 0},
		{"foreground then budget", []searchOutcome{{err: foreground}, {err: budget}}, core.ErrForegroundOnly, 0},
		{"budget then foreground", []searchOutcome{{err: budget}, {err: foreground}}, core.ErrForegroundOnly, 0},
		{"valid release and budget", []searchOutcome{{results: []core.Release{release}}, {err: budget}}, nil, 1},
		{"busy and budget", []searchOutcome{{err: core.ErrIndexerHostBusy}, {err: budget}}, core.ErrIndexerHostBusy, 0},
		{"empty success then busy", []searchOutcome{{}, {err: core.ErrIndexerHostBusy}}, core.ErrIndexerHostBusy, 0},
		{"all budget", []searchOutcome{{err: budget}, {err: budget}}, core.ErrBudgetExhausted, 0},
		{"skipped and budget", []searchOutcome{{skipped: true}, {err: budget}}, core.ErrBudgetExhausted, 0},
		{"unsupported and budget", []searchOutcome{{err: unsupported}, {err: budget}}, core.ErrBudgetExhausted, 0},
		{"unsupported and busy", []searchOutcome{{err: unsupported}, {err: core.ErrIndexerHostBusy}}, core.ErrIndexerHostBusy, 0},
		{"all skipped", []searchOutcome{{skipped: true}}, nil, 0},
		{"successful empty control", []searchOutcome{{}}, nil, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, coverage := core.WithSearchCoverage(context.Background())
			got, err := classifySearchOutcomes(ctx, tc.slots)
			if !errors.Is(err, tc.want) || len(got) != tc.wantCount {
				t.Fatalf("got (%d, %v), want (%d, %v)", len(got), err, tc.wantCount, tc.want)
			}
			slots := make([]searchSlot, len(tc.slots))
			for i, s := range tc.slots {
				slots[i] = searchSlot{finished: !s.skipped, skipped: s.skipped, results: s.results, err: s.err}
			}
			got, _, _, err = snapshotSearchSlots(slots, time.Now(), core.IndexerStatusTimedOut)
			if !errors.Is(err, tc.want) || len(got) != tc.wantCount {
				t.Fatalf("controlled search got (%d, %v), want (%d, %v)", len(got), err, tc.wantCount, tc.want)
			}
			wantIncomplete := false
			for _, s := range tc.slots {
				wantIncomplete = wantIncomplete || (!s.skipped && s.err != nil)
			}
			if coverage.Incomplete() != wantIncomplete {
				t.Fatalf("incomplete=%v, want %v", coverage.Incomplete(), wantIncomplete)
			}
		})
	}

	got, err := classifySearchOutcomes(context.Background(), []searchOutcome{{}, {err: budget}})
	if !errors.Is(err, core.ErrSourceUnavailable) || errors.Is(err, core.ErrBudgetExhausted) || len(got) != 0 {
		t.Fatalf("without coverage: results=%d err=%v, want source unavailable only", len(got), err)
	}
}

func TestManagerReusesSearchAndNZBAfterBudgetsExhausted(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	f := newFakeIndexer(t, "")
	cfg := testConfig(f.server.URL)
	cfg.DailyLimit, cfg.DailyGrabs = 3, 1 // caps + search + one NZB
	opts := Options{Vault: &testVault{}}
	m := NewManager(db, []config.Indexer{cfg}, opts)
	req := core.SearchRequest{Type: core.TypeMovie, Title: "The Signal", Year: 1999}
	results, err := m.Search(ctx, req)
	if err != nil || len(results) == 0 {
		t.Fatalf("initial search: %v %v", results, err)
	}
	if _, err = m.FetchNZB(ctx, results[0]); err != nil {
		t.Fatal(err)
	}
	if !m.Clients()[0].Exhausted(ctx) {
		t.Fatal("test did not exhaust limits")
	}
	// Recreate the manager to prove stored titles remain playable
	// after a server restart, with neither search nor download allowance left.
	m = NewManager(db, []config.Indexer{cfg}, opts)
	results, err = m.Search(ctx, req)
	if err != nil || len(results) == 0 {
		t.Fatalf("cached search was blocked by budgets: %v", err)
	}
	if b, err := m.FetchNZB(ctx, results[0]); err != nil || string(b) != fakeNZB {
		t.Fatalf("cached NZB: %v", err)
	}
	uncached := core.SearchRequest{Type: core.TypeMovie, Title: "Uncached"}
	if _, err := m.Search(ctx, uncached); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("uncached search bypassed allowance: %v", err)
	}
	rescueCtx, coverage := core.WithSearchCoverage(ctx)
	if results, err := m.SearchRescue(rescueCtx, uncached); err != nil || len(results) != 0 || !coverage.Incomplete() {
		t.Fatalf("rescue at budget limit: results=%d err=%v incomplete=%v", len(results), err, coverage.Incomplete())
	}
}
