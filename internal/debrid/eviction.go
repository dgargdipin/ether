package debrid

import (
	"maps"

	"github.com/braedonsaunders/ether/internal/ramcache"
)

// HoldIdleDisk reserves one namespace against new opens while it is
// cleared, and refuses to clear any namespace with live sources.
func (e *Engine) HoldIdleDisk(id string) (release func(), ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.openFiles[id] > 0 || e.clearingDisk[id] != nil {
		return nil, false
	}
	done := make(chan struct{})
	e.clearingDisk[id] = done
	return func() {
		e.mu.Lock()
		delete(e.clearingDisk, id)
		close(done)
		e.mu.Unlock()
	}, true
}

// EvictIdleMemory serializes RAM eviction with source acquisition.
func (e *Engine) EvictIdleMemory(ids, protected map[string]bool) (int64, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	busy := make(map[string]bool, len(protected)+len(e.openFiles))
	maps.Copy(busy, protected)
	for id := range e.openFiles {
		busy[id] = true
	}
	return e.memoryCache.Evict(ramcache.Debrid, ids, busy)
}
