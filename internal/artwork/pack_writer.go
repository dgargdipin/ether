package artwork

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const (
	packQueueBytes = 64 << 20
	packQueueCount = 512
	packBatchBytes = 8 << 20
	packBatchCount = 32
	packBatchDelay = 250 * time.Millisecond
)

type packWrite struct {
	key, ct         string
	raw             []byte
	used            time.Time
	kept, discarded atomic.Bool
	indexedKept     bool
	remove          bool
}

type packQueue struct {
	mu           sync.Mutex
	wake         chan struct{}
	pending      map[string]*packWrite
	waiting      []*packWrite
	active       []*packWrite
	bytes, count int
	closed       bool
}

func (q *packQueue) enqueue(w *packWrite) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.count == packQueueCount || q.bytes+len(w.raw) > packQueueBytes {
		return false
	}
	if prior := q.pending[w.key]; prior != nil && prior.kept.Load() {
		w.kept.Store(true)
	}
	q.pending[w.key] = w
	q.waiting = append(q.waiting, w)
	q.bytes += len(w.raw)
	q.count++
	if q.count >= packBatchCount || q.bytes >= packBatchBytes {
		select {
		case q.wake <- struct{}{}:
		default:
		}
	}
	return true
}

func (q *packQueue) lookup(key string) *packWrite {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.pending[key]
}

func (q *packQueue) promote(key string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	w := q.pending[key]
	if w == nil {
		return false
	}
	w.kept.Store(true)
	return true
}

func (q *packQueue) discard(match func(*packWrite) bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for key, w := range q.pending {
		if match(w) {
			w.discarded.Store(true)
			delete(q.pending, key)
		}
	}
	for _, batch := range [][]*packWrite{q.waiting, q.active} {
		for _, w := range batch {
			if match(w) {
				w.discarded.Store(true)
			}
		}
	}
}

func (q *packQueue) take() []*packWrite {
	q.mu.Lock()
	defer q.mu.Unlock()
	length, size := 0, 0
	for _, w := range q.waiting {
		if length > 0 && (length == packBatchCount || size+len(w.raw) > packBatchBytes) {
			break
		}
		length++
		size += len(w.raw)
	}
	batch := q.waiting[:length:length]
	q.active = batch
	q.waiting = q.waiting[length:]
	if len(q.waiting) == 0 {
		q.waiting = nil
	}
	return batch
}

func (q *packQueue) complete(batch []*packWrite) []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	var latePromotions []string
	for _, w := range batch {
		q.bytes -= len(w.raw)
		q.count--
		if w.kept.Load() && !w.indexedKept && !w.discarded.Load() {
			latePromotions = append(latePromotions, w.key)
		}
		if q.pending[w.key] == w {
			delete(q.pending, w.key)
		}
	}
	clear(batch)
	q.active = nil
	return latePromotions
}

func (q *packQueue) stop() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
}

func (v *packStore) runWriter(ctx context.Context) {
	ticker := time.NewTicker(packBatchDelay)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			v.queue.stop()
			// The store context is cancelled to stop producers and maintenance.
			// A separate context keeps accepted writes alive through shutdown.
			v.drainWrites(context.WithoutCancel(ctx))
			return
		case <-ticker.C:
		case <-v.queue.wake:
		}
		v.drainWrites(context.WithoutCancel(ctx))
	}
}

func (v *packStore) drainWrites(ctx context.Context) {
	// Bound each wake so shutdown and later flush events can take their turn.
	for range packQueueCount {
		batch := v.queue.take()
		if len(batch) == 0 {
			return
		}
		v.writeQueuedBatch(ctx, batch)
	}
}

func (v *packStore) writeQueuedBatch(ctx context.Context, batch []*packWrite) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := v.putBatch(ctx, batch, false)
	v.markDirty()
	if err != nil {
		v.log.Debug("could not persist queued artwork", "error", err)
		// A disk-full or pack error can block an append without making a
		// provider's no-store invalidation impossible.
		var invalidations []*packWrite
		for _, entry := range batch {
			if entry.remove {
				invalidations = append(invalidations, entry)
			}
		}
		if len(invalidations) > 0 && ctx.Err() == nil {
			if err := v.putBatch(ctx, invalidations, false); err != nil {
				v.log.Debug("could not invalidate queued artwork", "error", err)
			}
		}
	}
	latePromotions := v.queue.complete(batch)
	for _, key := range latePromotions {
		if err := v.promote(ctx, key); err != nil {
			v.log.Debug("could not keep queued artwork", "error", err)
		}
	}
}

func (v *packStore) promote(ctx context.Context, key string) error {
	_, err := v.db.ExecContext(ctx, `UPDATE artwork_entries SET kept=1 WHERE node=? AND key=? AND kept=0`, v.node, key)
	return err
}
