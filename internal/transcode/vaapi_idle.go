package transcode

import (
	"context"
	"sync"
)

// Background analysis shares resources across all managers on the node.
// Viewer encoder reservations preempt it regardless of format or device.
var vaapiCalibration calibrationGate

// WaitForIdleAnalysis reserves the node's shared analysis slot. The returned
// context is canceled when a viewer reserves an encoder. Call finish after
// all analysis subprocesses have exited. It reports whether work was preempted
// or canceled (false). A canceled caller gets no reservation.
func WaitForIdleAnalysis(ctx context.Context) (run context.Context, finish func() bool) {
	return vaapiCalibration.waitIdle(ctx)
}

type calibrationGate struct {
	mu      sync.Mutex
	changed chan struct{}
	active  int
	cancel  context.CancelFunc
	drained chan struct{}
}

func (g *calibrationGate) notifyLocked() {
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}

func (g *calibrationGate) beginEncode() func() {
	g.mu.Lock()
	g.active++
	drained := g.drained
	if g.cancel != nil {
		g.cancel()
	}
	g.mu.Unlock()
	// Runner.Run returns only after its canceled subprocess has been reaped.
	// Do not launch a viewer encoder while that subprocess can still run.
	if drained != nil {
		<-drained
	}
	return func() {
		g.mu.Lock()
		g.active--
		g.notifyLocked()
		g.mu.Unlock()
	}
}

func (g *calibrationGate) waitIdle(ctx context.Context) (context.Context, func() bool) {
	g.mu.Lock()
	for ctx.Err() == nil {
		if g.active == 0 && g.drained == nil {
			run, cancel := context.WithCancel(ctx)
			g.cancel, g.drained = cancel, make(chan struct{})
			g.mu.Unlock()
			return run, func() bool {
				g.mu.Lock()
				completed := run.Err() == nil
				cancel()
				close(g.drained)
				g.cancel, g.drained = nil, nil
				g.notifyLocked()
				g.mu.Unlock()
				return completed
			}
		}
		if g.changed == nil {
			g.changed = make(chan struct{})
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		g.mu.Lock()
	}
	g.mu.Unlock()
	return nil, nil
}
