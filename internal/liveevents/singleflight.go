package liveevents

import (
	"context"
	"sync"
	"time"
)

// singleflight deduplicates concurrent calls with the same key while allowing
// each waiting caller to cancel independently on its own context.
type singleflight[T any] struct {
	mu    sync.Mutex
	calls map[string]*sfCall[T]
}

type sfCall[T any] struct {
	done chan struct{}
	val  T
	err  error
}

// Do executes fn at most once concurrently for key. The flight owns its timeout,
// rooted in runCtx, while each caller can cancel its own wait.
func (g *singleflight[T]) Do(waitCtx context.Context, runCtx context.Context, timeout time.Duration, key string, fn func(context.Context) (T, error)) (T, error) {
	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[string]*sfCall[T])
	}
	if c, ok := g.calls[key]; ok {
		g.mu.Unlock()
		select {
		case <-c.done:
			return c.val, c.err
		case <-waitCtx.Done():
			var zero T
			return zero, waitCtx.Err()
		}
	}
	c := &sfCall[T]{done: make(chan struct{})}
	g.calls[key] = c
	g.mu.Unlock()

	go func() {
		defer func() {
			g.mu.Lock()
			delete(g.calls, key)
			g.mu.Unlock()
			close(c.done)
		}()
		ctx, cancel := context.WithTimeout(runCtx, timeout)
		defer cancel()
		c.val, c.err = fn(ctx)
	}()

	select {
	case <-c.done:
		return c.val, c.err
	case <-waitCtx.Done():
		var zero T
		return zero, waitCtx.Err()
	}
}
