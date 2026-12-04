package adapters

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// budgetLog is a quota-bearing background budget that records each charge
// and refund and denies the plugins in deny.
type budgetLog struct {
	mu      sync.Mutex
	deny    map[string]bool
	charged []string
}

func (b *budgetLog) ctx(ctx context.Context) context.Context {
	return core.WithQuotaBudget(ctx, func(_ context.Context, resource, source string, n int64) error {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.charged = append(b.charged, resource+":"+source+":"+map[bool]string{true: "+1", false: "-1"}[n > 0])
		if n > 0 && (n != 1 || b.deny[source]) {
			return core.ErrBudgetExhausted
		}
		return nil
	})
}

func (b *budgetLog) log() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.charged)
}

func askWith(h *DebridCacheHints, ctx context.Context, key string) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	h.SearchCacheHints(ctx, key, searchCands, func(map[string][]string) {})
}

// A warm-up or availability search asks only with a quota-bearing
// background budget: none, a nil one (typed or not) and a hook that
// approves everything ask nothing, reserve nothing and do not panic.
func TestDebridCacheHintsSearchNeedsQuotaBudget(t *testing.T) {
	caller := &searchCaller{}
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	h := newSearchHints(caller, clock, "p")
	warmup := core.WithIndexerPurpose(t.Context(), core.IndexerPurposeWarmup)
	approve := func(context.Context, string, string, int64) error { return nil }
	for name, ctx := range map[string]context.Context{
		"none":          warmup,
		"typed nil":     core.WithBackgroundBudget(warmup, core.BackgroundBudget(nil)),
		"nil quota":     core.WithQuotaBudget(warmup, nil),
		"approve":       core.WithBackgroundBudget(warmup, approve),
		"approve inner": core.WithBackgroundBudget(core.WithQuotaBudget(warmup, approve), approve),
		"availability":  core.WithBackgroundBudget(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeAvailability), approve),
	} {
		askWith(h, ctx, "movie:1")
		if n := len(caller.calls()); n != 0 {
			t.Fatalf("%s: asked %d times", name, n)
		}
	}
	if !h.SearchReady("movie:1") {
		t.Fatal("a refused search reserved the title")
	}
}

// The plugin is claimed before it is charged ("debrid", plugin, 1); a
// plugin the budget denies is released at once, so a later search asks it
// without waiting for the reservation or the spacing. Other purposes are
// not charged.
func TestDebridCacheHintsSearchDenialReleasesClaim(t *testing.T) {
	caller := &searchCaller{}
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	h := newSearchHints(caller, clock, "p", "q")
	b := &budgetLog{deny: map[string]bool{"q": true}}
	askWith(h, b.ctx(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeWarmup)), "movie:1")
	if got := caller.calls(); !slices.Equal(got, []string{"p"}) {
		t.Fatalf("asked %v, want only the plugin the budget paid for", got)
	}
	if got := b.log(); !slices.Equal(got, []string{"debrid:p:+1", "debrid:q:+1"}) {
		t.Fatalf("charged %v", got)
	}
	h.mu.Lock()
	_, reserved := h.reserved[searchHintKey{"q", "movie:1"}]
	inFlight, started := h.inFlight["q"], !h.started["q"].IsZero()
	h.mu.Unlock()
	if reserved || inFlight || started {
		t.Fatalf("the denied plugin kept its claim: reserved %v, in flight %v, started %v", reserved, inFlight, started)
	}
	askWith(h, core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), "movie:1")
	if got := caller.calls(); !slices.Equal(got, []string{"p", "q"}) {
		t.Fatalf("asked %v after the denial", got)
	}
	clock.add(searchHintSpacing)
	askWith(h, b.ctx(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeDetail)), "movie:2")
	if n := len(b.log()); n != 2 {
		t.Fatalf("a detail search was charged (%v)", b.log())
	}
}

// A charged ask that never started, because the plugin turned out busy
// when it was called, gives its unit back (a negative amount through
// core.SettleBackground) and its claim; one that ran keeps both.
func TestDebridCacheHintsSearchRefundsUnstartedAsk(t *testing.T) {
	caller := &searchCaller{busy: true}
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	h := newSearchHints(caller, clock, "p")
	b := &budgetLog{}
	availability := b.ctx(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeAvailability))
	askWith(h, availability, "movie:1")
	if got := b.log(); !slices.Equal(got, []string{"debrid:p:+1", "debrid:p:-1"}) {
		t.Fatalf("budget saw %v, want the charge refunded", got)
	}
	if !h.SearchReady("movie:1") {
		t.Fatal("the busy ask kept its claim")
	}
	caller.mu.Lock()
	caller.busy = false
	caller.mu.Unlock()
	clock.add(searchHintSpacing)
	askWith(h, availability, "movie:2")
	if got := b.log(); len(got) != 3 || got[2] != "debrid:p:+1" {
		t.Fatalf("budget saw %v, want one more charge and no refund", got)
	}
}
