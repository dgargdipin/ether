package resolver

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestTitlePageSearchKeepsCachedAnswerFreshness(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)}
	old := rel("old", "The.Signal.1999.1080p.BluRay.x264-GRP", 8000)
	replacement := rel("new", "The.Signal.1999.1080p.BluRay.x264-NEW", 8000)
	idx := &fakeIndexer{releases: []core.Release{replacement}}
	svc := New(idx, nil, nil, testCfg(), Options{Now: clock.now})
	defer svc.Close()
	title := matrixTitle()
	req := svc.searchRequest(t.Context(), title)
	ctx := core.WithCompleteDetailSearch(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeDetail))
	svc.storeSearchCache(req, []core.Release{old})
	before, ok := svc.searchEntryFor(req)
	if !ok {
		t.Fatal("missing initial cache entry")
	}
	clock.add(time.Minute)
	if got := svc.searchTitlePage(ctx, &req); len(got) != 1 || got[0].ID != old.ID {
		t.Fatalf("page did not read the existing answer: %+v", got)
	}
	after, ok := svc.searchEntryFor(req)
	if !ok || after.titlePage || after.refreshed != before.refreshed || after.expires != before.expires || idx.searches.Load() != 0 {
		t.Fatal("page changed the existing answer's freshness")
	}

	// A negative Play verdict must keep its authority even after the
	// underlying search answer expires.
	svc.setAvailability(t.Context(), int64(title.Key), false, time.Hour)
	if got := svc.searchTitlePage(ctx, &req); len(got) != 0 || idx.searches.Load() != 0 {
		t.Fatal("page used a cached release after a failed Play")
	}
	clock.add(before.expires.Sub(clock.now()) + time.Second)
	if got := svc.searchTitlePage(ctx, &req); len(got) != 0 || idx.searches.Load() != 0 {
		t.Fatal("page tried to revive the failed answer")
	}
	if !svc.searchNeedsRefresh(t.Context(), title, req) {
		t.Fatal("Play lost its refresh after the failed lookup")
	}
	if _, ok := svc.searchEntryFor(req); ok {
		t.Fatal("page extended the expired answer")
	}
}

func TestTitlePageSearchPublishesOnlyFreshAnswer(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)}
	old := rel("old", "The.Signal.1999.1080p.BluRay.x264-GRP", 8000)
	replacement := rel("new", "The.Signal.1999.1080p.BluRay.x264-NEW", 8000)
	idx := &fakeIndexer{releases: []core.Release{replacement}}
	svc := New(idx, nil, nil, testCfg(), Options{Now: clock.now})
	defer svc.Close()
	req := svc.searchRequest(t.Context(), matrixTitle())
	svc.storeSearchCache(req, []core.Release{old})
	entry, ok := svc.searchEntryFor(req)
	if !ok {
		t.Fatal("missing initial answer")
	}
	clock.add(entry.expires.Sub(clock.now()) + time.Second)
	ctx := core.WithCompleteDetailSearch(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeDetail))
	if got := svc.searchTitlePage(ctx, &req); len(got) != 1 || got[0].ID != replacement.ID {
		t.Fatalf("expired candidates were reused: %+v", got)
	}
	fresh, ok := svc.titlePageSearchAnswer(req)
	if !ok || len(fresh.results) != 1 || fresh.results[0].ID != replacement.ID || idx.searches.Load() != 1 {
		t.Fatal("Play cannot read the newly fetched page answer")
	}
	clock.add(time.Minute)
	svc.searchTitlePage(ctx, &req)
	again, ok := svc.titlePageSearchAnswer(req)
	if !ok || again.refreshed != fresh.refreshed || again.expires != fresh.expires || idx.searches.Load() != 1 {
		t.Fatal("a second page read extended the fetched answer")
	}
}
