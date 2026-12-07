package app

import (
	"context"
	"sync"
)

// appWork owns work that can outlive an HTTP request or event callback.
// Stop admission before cancelling so no job can race the shutdown wait.
type appWork struct {
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
	closed bool
	wg     sync.WaitGroup
}

func (g *appWork) start(run func(context.Context)) bool {
	// Standalone surfaces can run without an App.
	if g == nil {
		go run(context.Background())
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	if g.ctx == nil {
		g.ctx, g.cancel = context.WithCancel(context.Background())
	}
	ctx := g.ctx
	g.wg.Go(func() { run(ctx) })
	return true
}

func (g *appWork) close() {
	g.mu.Lock()
	g.closed = true
	if g.cancel != nil {
		g.cancel()
	}
	g.mu.Unlock()
	g.wg.Wait()
}
