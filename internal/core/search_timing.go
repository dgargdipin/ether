package core

import (
	"context"
	"maps"
	"sync"
	"time"
)

type searchTimingKey struct{}

type searchTiming struct {
	mu    sync.Mutex
	spans map[string]time.Duration
}

func WithSearchTiming(ctx context.Context) context.Context {
	return context.WithValue(ctx, searchTimingKey{}, &searchTiming{spans: make(map[string]time.Duration)})
}

func MeasureSearch(ctx context.Context, stage string) func() {
	t, _ := ctx.Value(searchTimingKey{}).(*searchTiming)
	if t == nil {
		return func() {}
	}
	start := time.Now()
	return func() {
		elapsed := time.Since(start)
		t.mu.Lock()
		t.spans[stage] += elapsed
		t.mu.Unlock()
	}
}

func SearchTimings(ctx context.Context) map[string]time.Duration {
	t, _ := ctx.Value(searchTimingKey{}).(*searchTiming)
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return maps.Clone(t.spans)
}
