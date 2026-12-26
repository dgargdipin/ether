package service

import (
	"context"
	"sync"
)

// Queue runs keyed background jobs on a fixed set of workers. A key that
// is already queued or running is not queued again, and jobs that don't fit
// the queue are dropped (the caller simply asks again on a later request),
// so a burst of listings can never pile up unbounded work or block a
// response.
type Queue struct {
	ctx  context.Context
	jobs chan bgJob

	mu      sync.Mutex
	pending map[string]bool // queued or running
	// idle is open while a job is queued or running (Idle).
	idle chan struct{}
}

type bgJob struct {
	key string
	run func(ctx context.Context)
}

// NewQueue starts workers that stop when ctx is cancelled; wg tracks them.
func NewQueue(ctx context.Context, wg *sync.WaitGroup, workers, depth int) *Queue {
	q := &Queue{ctx: ctx, jobs: make(chan bgJob, depth), pending: map[string]bool{}}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go q.worker(wg)
	}
	return q
}

// submit queues run under key. It reports whether the job was queued (false
// when the key is already pending, the queue is full or the server is
// shutting down).
func (q *Queue) Submit(key string, run func(ctx context.Context)) bool {
	if q.ctx.Err() != nil {
		return false
	}
	q.mu.Lock()
	if q.pending[key] {
		q.mu.Unlock()
		return false
	}
	q.pending[key] = true
	if q.idle == nil {
		q.idle = make(chan struct{})
	}
	q.mu.Unlock()
	select {
	case q.jobs <- bgJob{key: key, run: run}:
		return true
	default:
		q.done(key)
		return false
	}
}

func (q *Queue) worker(wg *sync.WaitGroup) {
	defer wg.Done()
	for {
		select {
		case <-q.ctx.Done():
			return
		case j := <-q.jobs:
			func() {
				defer q.done(j.key)
				defer func() { _ = recover() }() // a bad job must not kill the worker
				j.run(q.ctx)
			}()
		}
	}
}

func (q *Queue) done(key string) {
	q.mu.Lock()
	delete(q.pending, key)
	if len(q.pending) == 0 && q.idle != nil {
		close(q.idle)
		q.idle = nil
	}
	q.mu.Unlock()
}

// Idle returns nil when no job is queued or running, or a signal closed
// when the last one finishes.
func (q *Queue) Idle() <-chan struct{} {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.idle
}
