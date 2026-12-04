package releaseparse

import (
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

// The parser is called several times per release on the ranking path: video
// evidence, source suitability and custom formats each need a parsed name,
// and one pool is ranked once per profile and client. These small bounded
// caches remove that repeated regex work while keeping the result pure.
const (
	parseCacheEntries  = 4096
	yearCacheEntries   = 4096
	evidenceCacheLimit = 4096
)

type fifoEntry[V any] struct {
	key   string
	value V
}

// fifoCache is a bounded map with first-in first-out eviction. Ranking reads
// far more than it writes, so a read lock on hits and a plain slice for
// ordering is enough; per-hit recency is not worth a list update.
type fifoCache[V any] struct {
	mu      sync.RWMutex
	entries map[string]*fifoEntry[V]
	order   []*fifoEntry[V]
	next    int
	limit   int
	clone   func(V) V
}

func newFIFOCache[V any](limit int, clone func(V) V) *fifoCache[V] {
	return &fifoCache[V]{limit: limit, clone: clone}
}

func (c *fifoCache[V]) get(key string) (V, bool) {
	c.mu.RLock()
	entry, ok := c.entries[key]
	var value V
	if ok {
		value = entry.value
		if c.clone != nil {
			value = c.clone(value)
		}
	}
	c.mu.RUnlock()
	return value, ok
}

func (c *fifoCache[V]) put(key string, value V) {
	if c.limit <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]*fifoEntry[V], c.limit)
	}
	if _, exists := c.entries[key]; exists {
		return
	}
	if c.clone != nil {
		value = c.clone(value)
	}
	entry := &fifoEntry[V]{key: key, value: value}
	if len(c.order) < c.limit {
		c.order = append(c.order, entry)
	} else {
		delete(c.entries, c.order[c.next].key)
		c.order[c.next] = entry
		c.next = (c.next + 1) % c.limit
	}
	c.entries[key] = entry
}

var parsedReleases = newFIFOCache(parseCacheEntries, cloneReleaseInfo)
var releaseYears = newFIFOCache[int](yearCacheEntries, nil)
var videoEvidence = newFIFOCache[bool](evidenceCacheLimit, nil)

// cachedParse returns the memoized result for name, if any. Callers get their
// own copy of the slices so a caller can adjust Languages or Episodes without
// changing another release's parse.
func cachedParse(name string) (core.ReleaseInfo, bool) {
	return parsedReleases.get(name)
}

func storeParse(name string, info core.ReleaseInfo) {
	parsedReleases.put(name, info)
}

func cloneReleaseInfo(info core.ReleaseInfo) core.ReleaseInfo {
	info.Seasons = cloneInts(info.Seasons)
	info.Episodes = cloneInts(info.Episodes)
	info.AbsoluteEpisodes = cloneInts(info.AbsoluteEpisodes)
	info.Languages = cloneStrings(info.Languages)
	info.SubtitleLanguages = cloneStrings(info.SubtitleLanguages)
	return info
}

func cloneInts(in []int) []int {
	if len(in) == 0 {
		return nil
	}
	return append([]int(nil), in...)
}

func cloneStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	return append([]string(nil), in...)
}
