package identity

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

var backgroundByDB sync.Map // *sql.DB -> *backgroundWrites

type backgroundWrites struct {
	mu       sync.Mutex
	closed   bool
	work     sync.WaitGroup
	stop     context.CancelFunc
	ctx      context.Context
	queues   []func(context.Context) error
	activity *viewerActivity
}

// TrackBackgroundWrites attaches identity's detached writes to the store
// owner's lifetime. Register it before constructing identity services and
// call the returned function before closing the pool.
func TrackBackgroundWrites(db *sql.DB) func() {
	ctx, stop := context.WithCancel(context.Background())
	writes := &backgroundWrites{ctx: ctx, stop: stop}
	backgroundByDB.Store(db, writes)
	return func() {
		writes.mu.Lock()
		writes.closed = true
		writes.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stop := context.AfterFunc(ctx, writes.stop)
		defer stop()
		defer writes.stop()
		var draining sync.WaitGroup
		for _, closeQueue := range writes.queues {
			draining.Go(func() {
				if err := closeQueue(ctx); err != nil {
					slog.Warn("identity: pending writes at shutdown", "err", err)
				}
			})
		}
		draining.Go(writes.work.Wait)
		draining.Wait()
		backgroundByDB.Delete(db)
	}
}

func backgroundFor(db *sql.DB) *backgroundWrites {
	writes, _ := backgroundByDB.Load(db)
	background, _ := writes.(*backgroundWrites)
	return background
}

func (w *backgroundWrites) start(write func()) bool {
	if w == nil {
		go write()
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return false
	}
	w.work.Go(write)
	return true
}

func (w *backgroundWrites) activityTouches(db *sql.DB) *viewerActivity {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.activity == nil && !w.closed {
		w.activity = newViewerActivity(db)
		if w.activity.touches != nil {
			w.queues = append(w.queues, w.activity.touches.Close)
		}
	}
	return w.activity
}

func newIdentityTouches(db *sql.DB, name string, apply func(context.Context, int64, int64) error) *store.Outbox[int64, int64] {
	return store.NewOutbox(store.OutboxOptions[int64, int64]{
		SQLiteDB: db,
		Name:     name, Cap: 4096, Timeout: time.Second,
		MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
		Merge: func(old, next int64) int64 { return max(old, next) }, Apply: apply,
	})
}

func (w *backgroundWrites) trackQueue(closeQueue func(context.Context) error) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		_ = closeQueue(context.Background())
	} else {
		w.queues = append(w.queues, closeQueue)
	}
}
