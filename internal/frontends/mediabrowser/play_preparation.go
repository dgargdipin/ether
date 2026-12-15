package mediabrowser

import (
	"context"
	"sync"
	"time"
)

// playPreparations counts foreground play preparations (a PlaybackInfo that
// opens a stream) in this process, Jellyfin and Emby together, so
// background database writes can wait for SQLite's single writer to be free
// of them.
type playPreparations struct {
	mu     sync.Mutex
	active int
	idle   chan struct{}
}

// foregroundPlays is shared by every MediaBrowser instance in the process.
var foregroundPlays = &playPreparations{}

// begin marks one preparation running; the returned func ends it and is safe
// to call more than once.
func (p *playPreparations) begin() func() {
	if p == nil {
		return func() {}
	}
	p.mu.Lock()
	p.active++
	if p.idle == nil {
		p.idle = make(chan struct{})
	}
	p.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			p.active--
			if p.active == 0 && p.idle != nil {
				close(p.idle)
				p.idle = nil
			}
			p.mu.Unlock()
		})
	}
}

// waitIdle returns once no preparation is running, limit has passed or ctx
// is done, whichever is first. It reports how long it waited and whether a
// preparation was running when it was called. A caller always continues
// with its work afterwards: waiting defers it, never drops it.
func (p *playPreparations) waitIdle(ctx context.Context, limit time.Duration) (time.Duration, bool) {
	if p == nil || limit <= 0 {
		return 0, false
	}
	p.mu.Lock()
	running := p.active > 0
	p.mu.Unlock()
	if !running {
		return 0, false
	}
	start := time.Now()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for {
		p.mu.Lock()
		if p.active == 0 {
			p.mu.Unlock()
			return time.Since(start), true
		}
		idle := p.idle
		p.mu.Unlock()
		select {
		case <-idle:
		case <-timer.C:
			return time.Since(start), true
		case <-ctx.Done():
			return time.Since(start), true
		}
	}
}
