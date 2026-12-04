package usenet

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func poolPrefetchMax(f *Fetcher) int {
	f.mu.Lock()
	p := f.pools[0]
	f.mu.Unlock()
	p.sem.mu.Lock()
	defer p.sem.mu.Unlock()
	return p.sem.prefetchMax
}

// usenet.prefetchSharePercent changes how many of a provider's connections
// background prefetch may hold, live and on the existing pool.
func TestUpdateConfigChangesPrefetchShareLive(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	p := s.Provider("p", 20)
	f := newFetcher(t, []config.UsenetProvider{p}, Options{})
	if got := poolPrefetchMax(f); got != 5 {
		t.Fatalf("default prefetch slots %d, want 5 (25%% of 20)", got)
	}
	f.mu.Lock()
	before := f.pools[0]
	f.mu.Unlock()

	f.UpdateConfig(config.Usenet{Providers: []config.UsenetProvider{p}, MinIdle: -1, PrefetchSharePercent: 50})
	if got := poolPrefetchMax(f); got != 10 {
		t.Fatalf("prefetch slots %d after 50%%, want 10", got)
	}
	f.mu.Lock()
	same := f.pools[0] == before
	f.mu.Unlock()
	if !same {
		t.Fatal("changing the prefetch share replaced the pool")
	}

	f.UpdateConfig(config.Usenet{Providers: []config.UsenetProvider{p}, MinIdle: -1})
	if got := poolPrefetchMax(f); got != 5 {
		t.Fatalf("prefetch slots %d after reset, want 5", got)
	}
	// A learned or resized limit keeps the configured share.
	f.UpdateConfig(config.Usenet{Providers: []config.UsenetProvider{p}, MinIdle: -1, PrefetchSharePercent: 90})
	before.mu.Lock()
	before.share = 10
	before.mu.Unlock()
	before.applySize()
	if got := poolPrefetchMax(f); got != 9 {
		t.Fatalf("prefetch slots %d after resize to 10 at 90%%, want 9", got)
	}
}
