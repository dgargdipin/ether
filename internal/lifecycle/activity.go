package lifecycle

import "sync"

// Activity tracks finite work and signals when the last active job exits.
type Activity struct {
	mu   sync.Mutex
	busy int
	idle chan struct{}
}

func (a *Activity) Add() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.busy == 0 {
		a.idle = make(chan struct{})
	}
	a.busy++
}

func (a *Activity) Done() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.busy == 0 {
		panic("lifecycle: activity finished without being started")
	}
	a.busy--
	if a.busy == 0 {
		close(a.idle)
		a.idle = nil
	}
}

// Idle returns nil when no work is active, or a signal for this batch's drain.
func (a *Activity) Idle() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.idle
}

// Busy returns the number of active jobs.
func (a *Activity) Busy() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.busy
}
