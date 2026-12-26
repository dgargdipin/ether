package app

import (
	"context"
	"sync"
)

// listenLatch opens once the server is listening. Work that a server starts
// while it is being built, and that writes to the database or fetches on its
// own schedule, waits here first: before the server listens the only writer
// is startup itself, so startup's own reads and writes never queue behind a
// background job (and nothing they depend on runs out of time waiting).
//
// An App built without Serve (a test, a tool) has no listening moment. Its
// latch is open from the start.
type listenLatch struct {
	mu   sync.Mutex
	ch   chan struct{}
	open bool
	// held is work queued until the latch opens (afterListening).
	held []func()
}

// afterListening runs fn once the server listens: at once when it already
// does, otherwise on its own goroutine when the latch opens. Work queued
// by a server that never listens is dropped with it.
func (l *listenLatch) afterListening(fn func()) {
	l.mu.Lock()
	if !l.open {
		l.held = append(l.held, fn)
		l.mu.Unlock()
		return
	}
	l.mu.Unlock()
	fn()
}

func (l *listenLatch) channel() chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ch == nil {
		l.ch = make(chan struct{})
		if l.open {
			close(l.ch)
		}
	}
	return l.ch
}

func (l *listenLatch) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open {
		return
	}
	l.open = true
	if l.ch != nil {
		close(l.ch)
	}
	if held := l.held; len(held) > 0 {
		l.held = nil
		go func() {
			for _, fn := range held {
				fn()
			}
		}()
	}
}

// wait blocks until the server listens. It reports false when ctx ended first.
func (l *listenLatch) wait(ctx context.Context) bool {
	select {
	case <-l.channel():
		return true
	case <-ctx.Done():
		return false
	}
}

// nowListening releases everything that was held for the listening moment:
// the latch, and the catalogue's metadata refreshes.
func (a *App) nowListening() {
	if a.opts.fixtureBeforeListening != nil {
		a.opts.fixtureBeforeListening()
	}
	a.listening.release()
	if a.catalog != nil {
		a.catalog.ReleaseHydration()
	}
}
