// Package ramcache retains immutable playback data in the Go heap.
package ramcache

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/lru"
)

type Kind uint8

const (
	Debrid Kind = iota
	Usenet
	Transcode
)

type Key struct {
	Kind  Kind
	ID    string
	Tag   [8]byte
	Index int64
}

type Stats struct {
	RequestedBytes int64 `json:"requestedBytes"`
	LimitBytes     int64 `json:"limitBytes"`
	UsedBytes      int64 `json:"usedBytes"`
}

type entry struct {
	value any
	size  int64
}

// Cache shares one byte budget across the playback engines on this node.
// Callers may finish reading immutable values after eviction.
type Cache struct {
	requested     atomic.Int64
	mu            sync.Mutex
	items         *lru.Cache[Key, entry]
	sourceKeys    map[string]map[Key]struct{}
	usenetAliases map[string]map[string]struct{}
	usenetKeys    map[string]int
	budget        func() (capacity, headroom int64)
	limit         int64
	growth        int64
	reserved      int64
	epoch         uint64
	nextCheck     time.Time
	stop          chan struct{}
	done          chan struct{}
	closed        bool
}

func New() *Cache {
	c := &Cache{
		items: lru.New(lru.Options[Key, entry]{
			Cost: func(k Key, e entry) int64 { return e.size + int64(len(k.ID)) + 256 },
		}),
		sourceKeys:    make(map[string]map[Key]struct{}),
		usenetAliases: make(map[string]map[string]struct{}),
		usenetKeys:    make(map[string]int),
		budget:        hoststat.NewCacheMemory().Budget,
		stop:          make(chan struct{}),
		done:          make(chan struct{}),
	}
	go c.watch()
	return c
}

func (c *Cache) watch() {
	defer close(c.done)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-ticker.C:
			if c.requested.Load() > 0 {
				c.mu.Lock()
				c.check()
				c.mu.Unlock()
			}
		}
	}
}

func (c *Cache) Close() {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		c.setBudget(0)
		close(c.stop)
	}
	c.mu.Unlock()
	<-c.done
}

func (c *Cache) SetBudget(bytes int64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed && c.requested.Load() != bytes {
		c.setBudget(max(0, bytes))
	}
}

func (c *Cache) setBudget(bytes int64) {
	c.requested.Store(bytes)
	if bytes == 0 {
		c.clear()
	}
	c.nextCheck = time.Time{}
	c.check()
}

func (c *Cache) Clear() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	used := c.items.Cost()
	c.clear()
	return used
}

func (c *Cache) clear() {
	c.epoch++
	c.items.Clear()
	clear(c.sourceKeys)
	clear(c.usenetAliases)
	clear(c.usenetKeys)
}

func (c *Cache) Stats() Stats {
	if c == nil {
		return Stats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.check()
	// Cost includes a conservative allowance for keys and index overhead.
	used := c.items.Cost()
	return Stats{RequestedBytes: c.requested.Load(), LimitBytes: c.limit, UsedBytes: used}
}

func (c *Cache) check() {
	if c.requested.Load() == 0 {
		c.limit, c.growth = 0, 0
		return
	}
	now := time.Now()
	if now.Before(c.nextCheck) {
		return
	}
	c.nextCheck = now.Add(time.Second)
	used := c.items.Cost()
	capacity, headroom := c.budget()
	// Existing entries are already reflected in the process/host readings.
	// Keep reclaiming cold entries when there is a shortfall. Reserve room
	// for file reads that may still be allocating outside the cache lock.
	c.growth = max(0, headroom-c.reserved)
	c.limit = max(0, min(c.requested.Load(), capacity, used+headroom-c.reserved))
	c.trim(max(0, c.limit-c.reserved))
}

func (c *Cache) trim(target int64) {
	for c.items.Cost() > target {
		key, _, ok := c.items.Oldest()
		if !ok {
			break
		}
		c.remove(key)
	}
}

func (c *Cache) Get(key Key) any {
	if c == nil || c.requested.Load() == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, _ := c.items.Get(key)
	return e.value
}

func (c *Cache) Remove(key Key) {
	if c == nil || c.requested.Load() == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.remove(key)
}

// RemoveRelease drops shared source bytes for one release.
func (c *Cache) RemoveRelease(id string) {
	if c == nil || id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.sourceKeys[id] {
		c.remove(key)
	}
}

func (c *Cache) Put(key Key, value any, size int64) {
	c.put(key, value, size, nil)
}

func (c *Cache) put(key Key, value any, size int64, aliases map[string]struct{}) {
	if c == nil || c.requested.Load() == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.check()
	cost := size + int64(len(key.ID)) + 256
	if size <= 0 || cost > c.limit || cost > c.growth {
		c.remove(key)
		return
	}
	c.growth -= cost
	c.store(key, value, size)
	if key.Kind == Usenet && c.usenetKeys[key.ID] > 0 && c.usenetAliases[key.ID] == nil && len(aliases) > 0 {
		linked := make(map[string]struct{}, len(aliases))
		for id := range aliases {
			linked[id] = struct{}{}
		}
		c.usenetAliases[key.ID] = linked
	}
}

func (c *Cache) remove(key Key) {
	if c.items.Remove(key) {
		c.unindex(key)
	}
}

func (c *Cache) unindex(key Key) {
	if key.Kind == Usenet {
		c.usenetKeys[key.ID]--
		if c.usenetKeys[key.ID] == 0 {
			delete(c.usenetKeys, key.ID)
			delete(c.usenetAliases, key.ID)
		}
	}
	keys := c.sourceKeys[key.ID]
	delete(keys, key)
	if len(keys) == 0 {
		delete(c.sourceKeys, key.ID)
	}
}

func (c *Cache) store(key Key, value any, size int64) {
	c.items.Add(key, entry{value, size})
	if key.Kind == Usenet || key.Kind == Debrid {
		keys := c.sourceKeys[key.ID]
		if keys == nil {
			keys = make(map[Key]struct{})
			c.sourceKeys[key.ID] = keys
		}
		if _, indexed := keys[key]; !indexed && key.Kind == Usenet {
			c.usenetKeys[key.ID]++
		}
		keys[key] = struct{}{}
	}
	c.trim(max(0, c.limit-c.reserved))
}

// Load reserves capacity before reading an optional file into the heap. A
// rejected reservation or a failed read leaves serving the file to the caller.
func (c *Cache) Load(key Key, size int64, read func([]byte) error) []byte {
	if c == nil || c.requested.Load() == 0 || size <= 0 {
		return nil
	}
	c.mu.Lock()
	c.check()
	if e, ok := c.items.Get(key); ok {
		c.mu.Unlock()
		return e.value.([]byte)
	}
	cost := size + int64(len(key.ID)) + 256
	if cost > c.limit-c.reserved || cost > c.growth {
		c.mu.Unlock()
		return nil
	}
	c.growth -= cost
	c.reserved += cost
	epoch := c.epoch
	c.trim(c.limit - c.reserved)
	c.mu.Unlock()

	data := make([]byte, int(size))
	err := read(data)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.reserved -= cost
	if err != nil {
		return nil
	}
	if epoch == c.epoch && cost <= c.limit-c.reserved {
		c.store(key, data, size)
	}
	return data
}
