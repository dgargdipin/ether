package usenet

import (
	"sync"
	"time"
)

const (
	statStallWindow         = 5 * time.Minute
	statStallsToFirstStep   = 2
	statStallsToSequential  = 3
	statCleanBatchesToProbe = 4
	prefetchStatFanout      = 4
)

// statLimiter owns the learned limit and allows one recovery probe at a time.
// Each change of limit invalidates results from batches started at older limits.
type statLimiter struct {
	mu         sync.Mutex
	now        func() time.Time
	learned    int
	generation uint64
	stalls     []time.Time
	clean      int
	probing    bool
}

type statBatch struct {
	limit      int
	generation uint64
	probe      bool
}

func (l *statLimiter) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

func (l *statLimiter) limitLocked() int {
	if l.learned == 0 {
		return defaultStatPipelineLimit
	}
	return l.learned
}

func (l *statLimiter) limit() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limitLocked()
}

func (l *statLimiter) begin(ids int) statBatch {
	l.mu.Lock()
	defer l.mu.Unlock()
	current := l.limitLocked()
	batch := statBatch{limit: current, generation: l.generation}
	if ids < 2 || current == defaultStatPipelineLimit || l.probing ||
		l.clean < statCleanBatchesToProbe {
		return batch
	}
	l.probing = true
	batch.probe = true
	// Recovery changes the learned ceiling. statDepth still applies the
	// live and prefetch depth caps to the probe itself.
	batch.limit = defaultStatPipelineLimit
	if current == 1 {
		batch.limit = prefetchStatPipelineLimit
	}
	return batch
}

// finish records a mid-batch stall or resolves a recovery probe. A clean
// batch can promote the probe only if it actually sent a pipeline.
func (l *statLimiter) finish(batch statBatch, clean, stalled bool) (before, after int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	current := l.limitLocked()
	if batch.probe {
		l.probing = false
	}
	if batch.generation != l.generation {
		return current, current
	}
	if !batch.probe && !stalled {
		if clean && current < defaultStatPipelineLimit {
			l.clean = min(l.clean+1, statCleanBatchesToProbe)
		}
		return current, current
	}

	now := l.clock()
	next := current
	if batch.probe {
		if clean {
			next = batch.limit
		} else if stalled {
			// The old limit remains in force, including throughout the probe.
			l.clean = 0
		}
	} else {
		l.clean = 0
		recent := l.stalls[:0]
		for _, at := range l.stalls {
			if now.Sub(at) < statStallWindow {
				recent = append(recent, at)
			}
		}
		l.stalls = append(recent, now)
		switch {
		case current == defaultStatPipelineLimit && len(l.stalls) >= statStallsToFirstStep:
			next = prefetchStatPipelineLimit
		case current == prefetchStatPipelineLimit && len(l.stalls) >= statStallsToSequential:
			next = 1
		}
	}
	if next != current {
		l.learned = next
		l.generation++
		l.clean = 0
		l.stalls = l.stalls[:0]
	}
	return current, next
}
