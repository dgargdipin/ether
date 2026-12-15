package perftrace

import (
	"context"
	"sync"
	"time"
)

type catalogueKey struct{}

type CatalogueTiming struct {
	mu      sync.Mutex
	phase   string
	started time.Time
	spent   map[string]time.Duration
}

func WithCatalogueTiming(ctx context.Context) (context.Context, *CatalogueTiming) {
	timing := &CatalogueTiming{phase: "dispatch", started: time.Now(), spent: make(map[string]time.Duration)}
	return context.WithValue(ctx, catalogueKey{}, timing), timing
}

// CataloguePhase starts the next stage of a sequential catalogue handler.
// A timeout can snapshot the unfinished stage without waiting on the handler.
func CataloguePhase(ctx context.Context, phase string) {
	timing, _ := ctx.Value(catalogueKey{}).(*CatalogueTiming)
	if timing == nil {
		return
	}
	timing.mu.Lock()
	defer timing.mu.Unlock()
	now := time.Now()
	timing.spent[timing.phase] += now.Sub(timing.started)
	timing.phase, timing.started = phase, now
}

func (t *CatalogueTiming) Snapshot() (string, map[string]time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	spent := make(map[string]time.Duration, len(t.spent)+1)
	for phase, duration := range t.spent {
		spent[phase] = duration.Round(time.Millisecond)
	}
	spent[t.phase] = (t.spent[t.phase] + time.Since(t.started)).Round(time.Millisecond)
	return t.phase, spent
}
