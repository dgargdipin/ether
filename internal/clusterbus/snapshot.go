package clusterbus

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// Snapshot caches one immutable read result. The generation prevents an
// in-flight read from installing a value after a committed write.
type Snapshot[T any] struct {
	mu           sync.Mutex
	generation   atomic.Uint64
	value        T
	loaded       uint64
	expires      time.Time
	ready        bool
	invalidation *Invalidator
	ttl          time.Duration
	// inflight is the read under way for generation inflightGen. Readers
	// that miss together wait for it instead of reading the same rows.
	inflight    *snapshotLoad[T]
	inflightGen uint64
}

type snapshotLoad[T any] struct {
	done  chan struct{}
	value T
	err   error
}

// NewSnapshot follows committed writes on the cluster bus. A positive ttl
// bounds the impact of missed notifications during a rolling upgrade.
func NewSnapshot[T any](bus Bus, topic string, ttl time.Duration) *Snapshot[T] {
	s := &Snapshot[T]{ttl: ttl}
	s.invalidation = NewInvalidator(bus, topic, nil, func(context.Context, []string, bool) {
		s.Invalidate()
	})
	return s
}

func (s *Snapshot[T]) Close()      { s.invalidation.Close() }
func (s *Snapshot[T]) Invalidate() { s.generation.Add(1) }

func (s *Snapshot[T]) Changed() {
	s.Invalidate()
	s.invalidation.Notify("")
}

// Current reads an already loaded snapshot without starting a full read.
func (s *Snapshot[T]) Current() (T, bool) {
	if s == nil {
		var zero T
		return zero, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.value, s.ready && s.loaded == s.generation.Load() && (s.ttl == 0 || time.Now().Before(s.expires))
}

func (s *Snapshot[T]) Read(ctx context.Context, load func() (T, error)) (T, error) {
	if s == nil {
		return load()
	}
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}
	s.mu.Lock()
	generation := s.generation.Load()
	if s.ready && s.loaded == generation && (s.ttl == 0 || time.Now().Before(s.expires)) {
		value := s.value
		s.mu.Unlock()
		return value, nil
	}
	if call := s.inflight; call != nil && s.inflightGen == generation {
		s.mu.Unlock()
		select {
		case <-call.done:
			if call.err == nil {
				return call.value, nil
			}
			// The leader's read failed (its request may have ended);
			// read for this caller instead of sharing that error.
			return load()
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		}
	}
	call := &snapshotLoad[T]{done: make(chan struct{}), err: errSnapshotAbandoned}
	s.inflight, s.inflightGen = call, generation
	s.mu.Unlock()
	now := time.Now()
	defer func() {
		s.mu.Lock()
		if s.inflight == call {
			s.inflight = nil
		}
		if call.err == nil && generation == s.generation.Load() {
			s.value, s.loaded, s.ready = call.value, generation, true
			s.expires = now.Add(s.ttl)
		}
		s.mu.Unlock()
		close(call.done)
	}()
	call.value, call.err = load()
	return call.value, call.err
}

var errSnapshotAbandoned = errors.New("clusterbus: snapshot read did not return")
