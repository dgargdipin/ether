package resolver

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// onceIndexer answers each background allowance once, as the indexer budget
// does, and names a show's episodes by their date.
type onceIndexer struct {
	mu    sync.Mutex
	asked []string
}

func (*onceIndexer) Name() string { return "once" }

func (*onceIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return nil, core.ErrNotFound
}

func (i *onceIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	i.mu.Lock()
	i.asked = append(i.asked, fmt.Sprintf("%s daily=%v", req.Title, req.Daily))
	i.mu.Unlock()
	if err := core.SpendBackground(ctx, "hit", "once", 1); err != nil {
		return nil, err
	}
	name := "Evening.Desk." + req.Released.Format("2006.01.02") + ".1080p.WEB.H264-GRP"
	return []core.Release{withParsed(rel("r-"+req.Title, name, 1500))}, nil
}

func nextEpisodeSearchContext(ctx context.Context) context.Context {
	ctx = core.WithUnattendedSearch(core.WithSpeculativeGrabs(core.WithIndexerPurpose(ctx, core.IndexerPurposeWarmup)))
	return core.WithNextEpisodeAllowance(core.WithCachedIndexerSearch(ctx), &core.NextEpisodeAllowance{})
}

func TestNextEpisodeSearchIsNotLostToAnotherShow(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC)}
	idx := &onceIndexer{}
	s := New(idx, nil, nil, testCfg(), Options{Now: clock.now})
	defer s.Close()
	episode := func(show int64, name string) *core.Title {
		return &core.Title{Key: core.EpisodeKey(show, 3, 41), ShowKey: core.ShowKey(show), Type: core.TypeEpisode, ShowTitle: name,
			Season: 3, Episode: 41, Title: "Tonight", Released: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), Runtime: 30 * time.Minute}
	}

	// The dated names make the first show ask a second time, past its one
	// question. That is not an empty daily budget.
	s.SearchNextEpisode(nextEpisodeSearchContext(t.Context()), episode(500, "Evening Desk"))
	if want := []string{"Evening Desk daily=false", "Evening Desk daily=true"}; !slices.Equal(idx.asked, want) {
		t.Fatalf("the dated show asked %v, want %v", idx.asked, want)
	}
	idx.asked = nil
	other := episode(501, "Harbor Lane")
	if !s.SearchNextEpisode(nextEpisodeSearchContext(t.Context()), other) || len(idx.asked) == 0 || idx.asked[0] != "Harbor Lane daily=false" {
		t.Fatalf("another show's search asked %v", idx.asked)
	}

	// A real pause does not use the search up either.
	idx.asked = nil
	third, ctx := episode(502, "Late Ferry"), nextEpisodeSearchContext(t.Context())
	s.noteSpeculativeBudgetExhausted(core.WithIndexerPurpose(core.WithUnattendedSearch(t.Context()), core.IndexerPurposeWarmup))
	if s.SearchNextEpisode(ctx, third) || len(idx.asked) != 0 {
		t.Fatalf("searched during the pause: %v", idx.asked)
	}
	clock.add(detailBudgetRetry)
	if !s.SearchNextEpisode(ctx, third) || len(idx.asked) == 0 {
		t.Fatal("the search was lost during the pause")
	}
}
