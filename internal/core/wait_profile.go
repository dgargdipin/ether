package core

import (
	"context"
	"maps"
	"sync"
	"sync/atomic"
	"time"
)

type waitProfileKey struct{}

var waitProfileIDs atomic.Uint64

// WaitProfile collects named server-side phases for one request or job.
// Phase names are fixed at call sites and never contain request data.
type WaitProfile struct {
	ID     uint64
	mu     sync.Mutex
	phases map[string]WaitPhase
}

type WaitPhase struct {
	Count    int           `json:"count"`
	Duration time.Duration `json:"duration"`
}

func WithWaitProfile(ctx context.Context) (context.Context, *WaitProfile) {
	p := &WaitProfile{ID: waitProfileIDs.Add(1), phases: make(map[string]WaitPhase)}
	return context.WithValue(ctx, waitProfileKey{}, p), p
}

// CarryWaitProfile associates work performed on a service-owned context with
// the request that started it, while keeping the service's cancellation.
func CarryWaitProfile(dst, src context.Context) context.Context {
	if p, _ := src.Value(waitProfileKey{}).(*WaitProfile); p != nil {
		return context.WithValue(dst, waitProfileKey{}, p)
	}
	return dst
}

// MeasureWait returns a function that records the elapsed time since this
// call. When profiling is disabled it does no timing or bookkeeping.
func MeasureWait(ctx context.Context, phase string) func() {
	p, _ := ctx.Value(waitProfileKey{}).(*WaitProfile)
	if p == nil {
		return func() {}
	}
	start := time.Now()
	return func() {
		elapsed := time.Since(start)
		p.mu.Lock()
		stat := p.phases[phase]
		stat.Count++
		stat.Duration += elapsed
		p.phases[phase] = stat
		p.mu.Unlock()
	}
}

func (p *WaitProfile) Snapshot() map[string]WaitPhase {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.phases)
}
