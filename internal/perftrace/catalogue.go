package perftrace

import (
	"context"
	"sync"
	"time"
)

type catalogueKey struct{}
type catalogueBranchKey struct{}

type CatalogueTiming struct {
	mu sync.Mutex
	catalogueTimeline
	branches []*catalogueTimeline
}

type catalogueTimeline struct {
	name    string
	phase   string
	started time.Time
	spent   map[string]time.Duration
}

func WithCatalogueTiming(ctx context.Context) (context.Context, *CatalogueTiming) {
	timing := &CatalogueTiming{catalogueTimeline: newCatalogueTimeline("", "dispatch")}
	return context.WithValue(ctx, catalogueKey{}, timing), timing
}

func newCatalogueTimeline(name, phase string) catalogueTimeline {
	return catalogueTimeline{name: name, phase: phase, started: time.Now(), spent: make(map[string]time.Duration)}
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
	timing.next(phase)
}

// WithCatalogueBranch records one concurrent read without replacing the
// handler's current phase. Branch durations can overlap the handler and each
// other. The caller supplies a fixed diagnostic name.
func WithCatalogueBranch(ctx context.Context, name string) (context.Context, func()) {
	timing, _ := ctx.Value(catalogueKey{}).(*CatalogueTiming)
	if timing == nil {
		return ctx, func() {}
	}
	timing.mu.Lock()
	branch := newCatalogueTimeline(name, name)
	timing.branches = append(timing.branches, &branch)
	timing.mu.Unlock()
	return context.WithValue(ctx, catalogueBranchKey{}, &branch), func() {
		timing.mu.Lock()
		defer timing.mu.Unlock()
		branch.next("")
	}
}

// CatalogueBranchPhase starts a fixed stage only inside an opted-in read.
func CatalogueBranchPhase(ctx context.Context, phase string) {
	branch, _ := ctx.Value(catalogueBranchKey{}).(*catalogueTimeline)
	if branch == nil {
		return
	}
	timing := ctx.Value(catalogueKey{}).(*CatalogueTiming)
	timing.mu.Lock()
	defer timing.mu.Unlock()
	if branch.phase != "" {
		branch.next(branch.name + "_" + phase)
	}
}

func (t *catalogueTimeline) next(phase string) {
	now := time.Now()
	if t.phase != "" {
		t.spent[t.phase] += now.Sub(t.started)
	}
	t.phase, t.started = phase, now
}

func (t *CatalogueTiming) Snapshot() (string, map[string]time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	spent := make(map[string]time.Duration, len(t.spent)+1)
	now := time.Now()
	t.copyTimings(spent, now)
	for _, branch := range t.branches {
		branch.copyTimings(spent, now)
	}
	for phase, duration := range spent {
		spent[phase] = duration.Round(time.Millisecond)
	}
	return t.phase, spent
}

func (t *catalogueTimeline) copyTimings(spent map[string]time.Duration, now time.Time) {
	for phase, duration := range t.spent {
		spent[phase] += duration
	}
	if t.phase != "" {
		spent[t.phase] += now.Sub(t.started)
	}
}
