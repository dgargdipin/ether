package lifecycle

import (
	"context"
	"sync"
)

// Group owns work that can outlive an HTTP request or event callback.
// Stop admission before cancelling so no job can race the shutdown wait.
type Group struct {
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
	closed bool
	wg     sync.WaitGroup
}

func (g *Group) Start(run func(context.Context)) bool {
	ctx, done, ok := g.Enter(context.Background())
	if ok {
		go func() {
			defer done()
			run(ctx)
		}()
	}
	return ok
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
	g.wg.Add(1)
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(g.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
		g.wg.Done()
	}, true
}

func (g *Group) Close() {
	g.mu.Lock()
	g.closed = true
	if g.cancel != nil {
		g.cancel()
	}
	g.mu.Unlock()
	g.wg.Wait()
}
