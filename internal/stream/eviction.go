package stream

import "github.com/braedonsaunders/ether/internal/ramcache"

func (e *Engine) linkReleaseLocked(rel *release, aliases []string) {
	for _, id := range aliases {
		if id == "" {
			continue
		}
		if _, ok := rel.aliases[id]; ok {
			continue
		}
		if rel.aliases == nil {
			rel.aliases = make(map[string]struct{})
		}
		rel.aliases[id] = struct{}{}
		e.hot.extended.LinkUsenet(id, rel.digest)
	}
}

func (e *Engine) putHot(rel *release, key segKey, seg *segData) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !rel.trimmed && rel.refs > 0 {
		e.hot.put(key, seg, rel.aliases)
	}
}

// beginCacheWrite pins this release instance through a disk write that
// isn't owned by a segment flight. The trim and admission use the same
// mutex, so a writer either finishes before trim or is refused after it.
func (e *Engine) beginCacheWrite(rel *release, id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || rel.trimmed || e.clearingDisk[id] != nil {
		return false
	}
	rel.refs++
	e.cacheWriters[id]++
	e.wg.Add(1)
	return true
}

func (e *Engine) endCacheWrite(rel *release, id string) {
	defer e.wg.Done()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cacheWriters[id]--; e.cacheWriters[id] == 0 {
		delete(e.cacheWriters, id)
	}
	rel.unrefLocked()
	e.trimReleasesLocked()
}

// HoldIdleDisk reserves one disk namespace until clear finishes. Existing
// readers and publishers hold refs, while new opens of that namespace wait
// without holding the engine lock.
func (e *Engine) HoldIdleDisk(id string) (unhold func(), ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cacheWriters[id] > 0 || e.clearingDisk[id] != nil {
		return nil, false
	}
	for _, el := range e.releases {
		rel := el.Value.(*release)
		if _, match := rel.aliases[id]; match && rel.refs > 0 {
			return nil, false
		}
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

// lockForCacheOpen takes e.mu after any targeted disk eviction completes.
func (e *Engine) lockForCacheOpen(aliases []string) {
	e.mu.Lock()
	for {
		var done chan struct{}
		for _, id := range aliases {
			if done = e.clearingDisk[id]; done != nil {
				break
			}
		}
		if done == nil {
			return
		}
		e.mu.Unlock()
		<-done
		e.mu.Lock()
	}
}

// DecodedEviction describes the engine hot buffer and shared Usenet RAM
// independently. Both layers use the NZB digest as their cache key.
type DecodedEviction struct {
	HotBytes, MemoryBytes       int64
	HotRetained, MemoryRetained bool
}

// EvictIdleDecoded flushes decoded bytes for one external release ID, or
// all releases for an empty ID. The same mutex serializes acquisition and
// eviction. Sources, fetches and repairs hold references until they finish
// publishing, including fetches whose original caller has left.
func (e *Engine) EvictIdleDecoded(id string, protected map[string]bool) DecodedEviction {
	e.mu.Lock()
	defer e.mu.Unlock()
	var targets map[string]bool
	if id != "" {
		targets = map[string]bool{}
		e.hot.extended.UsenetDigests(id, targets)
	}
	busy := map[string]bool{}
	for id := range protected {
		e.hot.extended.UsenetDigests(id, busy)
	}
	inUse := false
	for digest, el := range e.releases {
		rel := el.Value.(*release)
		if _, matches := rel.aliases[id]; targets != nil && matches {
			targets[digest] = true
		}
		if rel.refs > 0 {
			busy[digest] = true
			// A publisher may not have produced its first cache entry yet.
			// Report the flush as partial while it still owns this content.
			inUse = inUse || targets == nil || targets[digest]
		}
		for alias := range rel.aliases {
			if protected[alias] {
				busy[digest] = true
				break
			}
		}
	}
	hot, hotRetained := e.hot.evict(targets, busy)
	memory, memoryRetained := e.hot.extended.Evict(ramcache.Usenet, targets, busy)
	return DecodedEviction{hot, memory, hotRetained || inUse, memoryRetained || inUse}
}
