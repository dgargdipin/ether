package lifecycle

import (
	"context"
	"log/slog"
	"runtime/debug"
	"sync"
)

// Group owns work that can outlive an HTTP request or event callback.
// Stop admission before cancelling so no job can race the shutdown wait.
type Group struct {
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
	closed bool
	work   Activity
}

// Start runs work on its own goroutine. A panic in the work is logged with
// its stack and ends only that job: one broken background job must not take
// the whole server down with it.
func (g *Group) Start(run func(context.Context)) bool {
	ctx, done, ok := g.Enter(context.Background())
	if ok {
		go func() {
			defer done()
			defer recoverJob()
			run(ctx)
		}()
	}
	return ok
}

func recoverJob() {
	if v := recover(); v != nil {
		slog.Error("background job panicked", "component", "lifecycle", "panic", v, "stack", string(debug.Stack()))
	}
}

// Enter tracks work with a caller-owned context until its returned cleanup runs.
func (g *Group) Enter(parent context.Context) (context.Context, func(), bool) {
	if g == nil {
		return parent, func() {}, true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil, nil, false
	}
	if g.ctx == nil {
		g.ctx, g.cancel = context.WithCancel(context.Background())
	}
	g.work.Add()
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(g.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
		g.work.Done()
	}, true
}

// Idle reports the drain signal of currently active jobs.
func (g *Group) Idle() <-chan struct{} { return g.work.Idle() }

// Stop closes admission, cancels the group and returns its drain signal.
// The signal is nil if no jobs remain.
func (g *Group) Stop() <-chan struct{} {
	g.mu.Lock()
	g.closed = true
	if g.cancel != nil {
		g.cancel()
	}
	g.mu.Unlock()
	return g.Idle()
}

func (g *Group) Close() {
	if idle := g.Stop(); idle != nil {
		<-idle
	}
}
