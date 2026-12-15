package availability

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// busyIndexers serves feeds that post `rate` releases a minute (several pages
// between polls), counting each request that passed admission.
type busyIndexers struct {
	sources []core.ReleaseFeed
	start   time.Time
	now     *time.Time
	rate    map[string]int
	hits    map[string]int // requests per source
	heads   map[string]int // first-page feed requests per source

}

func (b *busyIndexers) FeedSources() []core.ReleaseFeed { return b.sources }

func (b *busyIndexers) Recent(ctx context.Context, id string, offset, limit int) ([]core.Release, error) {
	if err := core.SpendBackground(ctx, "hit", id, 1); err != nil {
		return nil, err
	}
	b.hits[id]++
	if offset == 0 {
		b.heads[id]++
	}
	posted := int(b.now.Sub(b.start)/time.Minute) * b.rate[id]
	var out []core.Release
	for i := posted - 1 - offset; i >= 0 && len(out) < limit; i-- {
		out = append(out, core.Release{ID: fmt.Sprintf("%s-%d", id, i), Name: "Unrelated.Upload", Indexer: id,
			PubDate: b.start.Add(time.Duration(i) * time.Minute / time.Duration(b.rate[id]))})
	}
	return out, nil
}

// Feed polls stay within each allowance even with a large waiting catalogue.
func TestBackgroundTrafficStaysWithinEachIndexerAllowance(t *testing.T) {
	x := setup(t)
	x.c.Availability.Verify = false
	x.c.Availability.CatchUp = false
	x.now = time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	b := &busyIndexers{start: x.now.Add(-time.Hour), now: &x.now,
		sources: []core.ReleaseFeed{
			{ID: "geek", Name: "Geek", Generation: "g", Supported: true, PageMax: 100},
			{ID: "slug", Name: "Slug", Generation: "g", Supported: true, PageMax: 100},
			{ID: "site", Name: "Site", Generation: "g", Supported: true, SinglePage: true},
			{ID: "addon", Name: "Addon", Generation: "g"},
		},
		rate: map[string]int{"geek": 8, "slug": 3, "site": 1},
		hits: map[string]int{}, heads: map[string]int{}}
	titles := map[core.RatingKey]core.Title{}
	for i := 1; i <= 200; i++ {
		k := core.MovieKey(int64(i))
		titles[k] = core.Title{Key: k, Type: core.TypeMovie, Title: fmt.Sprintf("Film %d", i), Year: 2026, IDs: core.IDs{TMDB: int64(i)},
			Released: x.now.Add(-time.Duration(i%50+1) * 24 * time.Hour), Popularity: float64(i)}

	}
	x.cat.titles = titles
	x.s.d.Catalog = probeCatalog{fakeCatalog: x.cat}
	x.s.d.Feeds = b
	x.s.d.Search = func(context.Context, core.SearchRequest) ([]core.Release, error) {
		t.Fatal("idle feed monitoring searched for a title")
		return nil, nil
	}
	x.cycleFor(t, 24*time.Hour)

	allowance := x.s.budgets().IndexerAllowance(0)
	for _, f := range b.sources {
		if b.hits[f.ID] > allowance {
			t.Errorf("%s: %d background requests in a day, allowance %d", f.ID, b.hits[f.ID], allowance)
		}
		if f.Supported && b.heads[f.ID] < 47 {
			t.Errorf("%s: %d head polls in a day, want one every 30 minutes", f.ID, b.heads[f.ID])
		}
	}
}

func TestAdmitPluginUsenetCheckDailyAllowanceAndReset(t *testing.T) {
	ctx := context.Background()
	x := setup(t)
	x.c.Availability.Verify = false // must not require Ether's own title verification
	x.c.Availability.PluginUsenetChecks = 2
	x.c.Availability.ReservePercent = 80
	x.now = time.Date(2026, 11, 22, 18, 30, 0, 0, time.UTC)
	wantReset := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)

	// Plugin A can spend up to 2 background checks; returned context carries
	// background priority and foreground reserve.
	bgCtx1, refund1, reset1, err := x.s.AdmitPluginUsenetCheck(ctx, "plug.a")
	if err != nil {
		t.Fatalf("first admit: %v", err)
	}
	if !reset1.Equal(wantReset) {
		t.Fatalf("resetAt = %v, want %v", reset1, wantReset)
	}
	if !core.IsBackgroundCheck(bgCtx1) || core.ForegroundReserve(bgCtx1) != 80 {
		t.Fatalf("bgCtx missing background/reserve markers: bg=%v reserve=%d", core.IsBackgroundCheck(bgCtx1), core.ForegroundReserve(bgCtx1))
	}

	_, _, _, err = x.s.AdmitPluginUsenetCheck(ctx, "plug.a")
	if err != nil {
		t.Fatalf("second admit: %v", err)
	}

	// Third check for plugin A is refused with ErrBudgetExhausted and next UTC midnight.
	_, _, reset3, err := x.s.AdmitPluginUsenetCheck(ctx, "plug.a")
	if !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("third admit err = %v, want core.ErrBudgetExhausted", err)
	}
	if !reset3.Equal(wantReset) {
		t.Fatalf("exhausted resetAt = %v, want %v", reset3, wantReset)
	}

	// Plugin B has an independent per-plugin allowance in availability_budget.
	if _, _, _, err := x.s.AdmitPluginUsenetCheck(ctx, "plug.b"); err != nil {
		t.Fatalf("plugin B admit failed while plugin A exhausted: %v", err)
	}
	if got := x.s.used(ctx, PluginUsenetCheckBucket("plug.a")); got != 2 {
		t.Fatalf("plug.a used = %d, want 2", got)
	}
	if got := x.s.used(ctx, PluginUsenetCheckBucket("plug.b")); got != 1 {
		t.Fatalf("plug.b used = %d, want 1", got)
	}

	// Refund is idempotent and returns exactly 1 slot.
	refund1()
	refund1()
	if got := x.s.used(ctx, PluginUsenetCheckBucket("plug.a")); got != 1 {
		t.Fatalf("plug.a used after idempotent refund = %d, want 1", got)
	}
	if _, _, _, err := x.s.AdmitPluginUsenetCheck(ctx, "plug.a"); err != nil {
		t.Fatalf("re-admit after refund: %v", err)
	}

	// Next UTC day resets the allowance.
	x.now = wantReset.Add(time.Second)
	if _, _, resetNext, err := x.s.AdmitPluginUsenetCheck(ctx, "plug.a"); err != nil {
		t.Fatalf("admit after UTC midnight rollover: %v", err)
	} else if !resetNext.Equal(wantReset.Add(24 * time.Hour)) {
		t.Fatalf("next-day resetAt = %v, want %v", resetNext, wantReset.Add(24*time.Hour))
	}

	// Setting allowance to 0 disables background checks immediately.
	x.c.Availability.PluginUsenetChecks = 0
	if _, _, _, err := x.s.AdmitPluginUsenetCheck(ctx, "plug.c"); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("zero allowance err = %v, want core.ErrBudgetExhausted", err)
	}
}

func TestUnlimitedIndexerBypassesAssumedAvailabilityBudget(t *testing.T) {
	ctx := context.Background()
	x := setup(t)
	x.c.Availability.Verify = false
	x.now = time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	b := &busyIndexers{
		start: x.now.Add(-time.Hour),
		now:   &x.now,
		sources: []core.ReleaseFeed{
			{ID: "unlimited", Name: "Unlimited", Generation: "g", Supported: true, UnlimitedDailyLimit: true, PageMax: 100},
			{ID: "capped", Name: "Capped", Generation: "g", Supported: true, DailyFeedLimit: 48, PageMax: 100},
		},
		rate: map[string]int{"unlimited": 1, "capped": 1},
		hits: map[string]int{}, heads: map[string]int{},
	}
	x.s.d.Feeds = b
	if got := x.s.budgets().FeedRequests; got != 100 {
		t.Fatalf("FeedRequests with one unlimited + one unknown = %d, want 100", got)
	}
	searchCtx := x.s.budgetContext(ctx, titleSearch)
	for i := range 250 {
		if err := core.SpendBackground(searchCtx, "hit", "unlimited", 1); err != nil {
			t.Fatalf("unlimited spend %d failed: %v", i, err)
		}
	}
	// Companion capped indexer still has its own non-head-poll allowance intact.
	if err := core.SpendBackground(searchCtx, "hit", "capped", 1); err != nil {
		t.Fatalf("capped companion spend failed: %v", err)
	}
}

func TestCancelledPaceWaitRefundsEveryBucket(t *testing.T) {
	for _, tc := range []struct {
		name    string
		feed    core.ReleaseFeed
		effort  string
		buckets []string
	}{
		{"capped indexer", core.ReleaseFeed{ID: "f", Name: "Fake", Generation: "one", Supported: true, DailyLimit: 1000, DailyFeedLimit: 1000, PageMax: 100},
			"", []string{indexerBucket("f"), feedPagesBucket("f"), "feedRequests"}},
		{"unlimited indexer with custom budgets", core.ReleaseFeed{ID: "f", Name: "Fake", Generation: "one", Supported: true, UnlimitedDailyLimit: true, PageMax: 100},
			"custom", []string{"feedRequests"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := setup(t)
			x.c.Availability.Effort = tc.effort
			x.f.sources = []core.ReleaseFeed{tc.feed}
			x.s.d.Pace = time.Hour
			ctx := core.WithIndexerPurpose(x.s.budgetContext(context.Background(), feedPage), core.IndexerPurposeFeed)
			// The first request takes the indexer's pace slot; the next one waits.
			if _, err := core.ReserveBackground(ctx, "hit", "f", 1); err != nil {
				t.Fatal(err)
			}
			before := map[string]int64{}
			for _, b := range tc.buckets {
				before[b] = x.s.used(context.Background(), b)
				if before[b] != 1 {
					t.Fatalf("%s used = %d after the first request, want 1", b, before[b])
				}
			}
			waiting, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() {
				_, err := core.ReserveBackground(waiting, "hit", "f", 1)
				done <- err
			}()
			deadline := time.Now().Add(10 * time.Second)
			for x.s.used(context.Background(), "feedRequests") == before["feedRequests"] {
				if time.Now().After(deadline) {
					cancel()
					t.Fatal("second request never reached the pace wait")
				}
				time.Sleep(5 * time.Millisecond)
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			for _, b := range tc.buckets {
				if got := x.s.used(context.Background(), b); got != before[b] {
					t.Errorf("%s used = %d after a cancelled wait, want %d", b, got, before[b])
				}
			}
		})
	}
}
