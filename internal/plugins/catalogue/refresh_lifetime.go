package catalogue

import (
	"context"
	"sync"
)

// A marketplace set shares this lifetime with its services, including any
// service that was removed from the active configuration during a refresh.
type refreshLifetime struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	active sync.WaitGroup
}

func newRefreshLifetime() *refreshLifetime {
	ctx, cancel := context.WithCancel(context.Background())
	return &refreshLifetime{ctx: ctx, cancel: cancel}
}

func (l *refreshLifetime) begin(parent context.Context) (context.Context, func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.ctx.Err(); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(l.ctx, cancel)
	l.active.Add(1)
	return ctx, func() {
		stop()
		cancel()
		l.active.Done()
	}, nil
}

func (l *refreshLifetime) close() {
	l.mu.Lock()
	l.cancel()
	l.mu.Unlock()
	l.active.Wait()
}

type refreshResult struct {
	done chan struct{}
	idx  Index
	err  error
}

// refreshFlight coalesces work while registering the worker before launch.
// A caller can stop waiting without losing track of the worker at shutdown.
type refreshFlight struct {
	mu      sync.Mutex
	current *refreshResult
}

func (f *refreshFlight) start(l *refreshLifetime, parent context.Context, work func(context.Context) (Index, error)) (*refreshResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.current != nil {
		return f.current, nil
	}
	ctx, finish, err := l.begin(parent)
	if err != nil {
		return nil, err
	}
	result := &refreshResult{done: make(chan struct{})}
	f.current = result
	go func() {
		defer finish()
		result.idx, result.err = work(ctx)
		f.mu.Lock()
		f.current = nil
		close(result.done)
		f.mu.Unlock()
	}()
	return result, nil
}
