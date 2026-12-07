package identity

import (
	"database/sql"
	"sync"
)

var backgroundByDB sync.Map // *sql.DB -> *backgroundWrites

type backgroundWrites struct {
	mu     sync.Mutex
	closed bool
	work   sync.WaitGroup
}

// TrackBackgroundWrites attaches identity's detached writes to the store
// owner's lifetime. Register it before constructing identity services and
// call the returned function before closing the pool.
func TrackBackgroundWrites(db *sql.DB) func() {
	writes := &backgroundWrites{}
	backgroundByDB.Store(db, writes)
	return func() {
		writes.mu.Lock()
		writes.closed = true
		writes.mu.Unlock()
		writes.work.Wait()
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
