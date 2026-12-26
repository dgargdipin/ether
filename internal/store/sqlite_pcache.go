// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in THIRD_PARTY_NOTICES.md.
//
// Adapted from modernc.org/sqlite's pcache/pool.go and pagecache_trampolines.go.

package store

import (
	"container/list"
	"sync"
	"sync/atomic"
	"unsafe"

	"modernc.org/libc"
	"modernc.org/libc/sys/types"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	pcacheLookup = iota
	pcacheCreateEasy
	pcacheCreateForce
)

// SQLite holds an opaque integer handle for each cache. Only the Go registry
// holds the cache pointer, and each cache owns its pages and LRU.
var sqlitePageCache = sqliteCacheRegistry{caches: make(map[uintptr]*sqliteCache)}

type sqliteCacheRegistry struct {
	mu             sync.RWMutex
	next           uintptr
	caches         map[uintptr]*sqliteCache
	created, alloc atomic.Int64
}

func (r *sqliteCacheRegistry) Stats() struct{ Caches, Allocs int64 } {
	return struct{ Caches, Allocs int64 }{r.created.Load(), r.alloc.Load()}
}

func (r *sqliteCacheRegistry) lookup(handle uintptr) *sqliteCache {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.caches[handle]
}

type sqliteCache struct {
	// SQLite serializes callbacks on a cache even in shared-cache mode.
	// This mutex makes the serialization visible to Go's race detector.
	mu sync.Mutex

	tls                 *libc.TLS
	pageSize, extraSize types.Size_t
	purgeable           bool
	wait                func()
	target              int
	pages               map[uint32]*sqliteCachedPage
	lru                 list.List // unpinned pages, most recently unpinned first

	// Deletion can leave this upper bound high. Truncate recomputes it
	// during any sweep, so discard and LRU eviction never need a scan.
	maxKey uint32
}

type sqliteCachedPage struct {
	stub, buf, extra uintptr
	key              uint32
	lru              *list.Element // nil while pinned
}

// SQLite sees the leading sqlite3_pcache_page fields. The trailing key lets
// xUnpin find the entry without a second map keyed by the stub address.
type sqlitePageStub struct {
	sqlite3.Tsqlite3_pcache_page
	key uint32
}

const sqlitePageStubKey = unsafe.Offsetof(sqlitePageStub{}.key)

func createSQLitePCache(_ *libc.TLS, pageSize, extraSize, purgeable int32) uintptr {
	c := &sqliteCache{
		tls:       libc.NewTLS(),
		pageSize:  types.Size_t(pageSize),
		extraSize: types.Size_t(extraSize),
		purgeable: purgeable != 0,
		wait:      upgradePageCacheWait(purgeable != 0),
		pages:     make(map[uint32]*sqliteCachedPage),
	}

	r := &sqlitePageCache
	r.mu.Lock()
	defer r.mu.Unlock()
	for {
		r.next++
		if r.next != 0 && r.caches[r.next] == nil {
			r.caches[r.next] = c
			r.created.Add(1)
			return r.next
		}
	}
}

func sizeSQLitePCache(_ *libc.TLS, handle uintptr, target int32) {
	c := sqlitePageCache.lookup(handle)
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.target = max(0, int(target))
	c.trim()
}

func countSQLitePCache(_ *libc.TLS, handle uintptr) int32 {
	c := sqlitePageCache.lookup(handle)
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return int32(len(c.pages))
}

func fetchSQLitePCache(_ *libc.TLS, handle uintptr, key uint32, mode int32) uintptr {
	c := sqlitePageCache.lookup(handle)
	if c == nil {
		return 0
	}
	if c.wait != nil {
		c.wait()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if p := c.pages[key]; p != nil {
		c.pin(p)
		return p.stub
	}
	if mode == pcacheLookup {
		return 0
	}
	if c.target > 0 && len(c.pages) >= c.target {
		switch mode {
		case pcacheCreateEasy:
			// SQLite may spill dirty pages, then retry with CreateForce.
			return 0
		case pcacheCreateForce:
			// If all pages are pinned, overcommit to let SQLite proceed.
			c.evictOldest()
		}
	}

	p := c.allocate(key)
	if p == nil {
		return 0
	}
	c.pages[key] = p
	c.maxKey = max(c.maxKey, key)
	return p.stub
}

func unpinSQLitePCache(_ *libc.TLS, handle, stub uintptr, discard int32) {
	c := sqlitePageCache.lookup(handle)
	if c == nil || stub == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	// The key resides in libc memory and is read under the cache mutex.
	key := libc.AtomicLoadNUint32(stub+sqlitePageStubKey, 0)
	p := c.pages[key]
	if p == nil || p.stub != stub || p.lru != nil {
		return
	}
	if discard != 0 || !c.purgeable {
		c.remove(p)
		return
	}
	p.lru = c.lru.PushFront(p)
	c.trim()
}

func rekeySQLitePCache(_ *libc.TLS, handle, stub uintptr, oldKey, newKey uint32) {
	c := sqlitePageCache.lookup(handle)
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	p := c.pages[oldKey]
	if p == nil || p.stub != stub {
		return
	}
	if collider := c.pages[newKey]; collider != nil && collider != p {
		// SQLite guarantees the colliding page is unpinned.
		c.remove(collider)
	}
	delete(c.pages, oldKey)
	p.key = newKey
	libc.AssignPtrUint32(stub+sqlitePageStubKey, newKey)
	c.pages[newKey] = p
	c.maxKey = max(c.maxKey, newKey)
}

func truncateSQLitePCache(_ *libc.TLS, handle uintptr, limit uint32) {
	c := sqlitePageCache.lookup(handle)
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.pages) == 0 || limit > c.maxKey {
		return
	}
	c.maxKey = 0
	for key, p := range c.pages {
		if key >= limit {
			c.remove(p)
		} else {
			c.maxKey = max(c.maxKey, key)
		}
	}
}

func destroySQLitePCache(_ *libc.TLS, handle uintptr) {
	r := &sqlitePageCache
	r.mu.Lock()
	c := r.caches[handle]
	delete(r.caches, handle)
	r.mu.Unlock()
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.pages {
		c.free(p)
	}
	c.tls.Close()
}

func shrinkSQLitePCache(_ *libc.TLS, handle uintptr) {
	c := sqlitePageCache.lookup(handle)
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.evictOldest() {
	}
}

func (c *sqliteCache) allocate(key uint32) *sqliteCachedPage {
	buf := libc.Xmalloc(c.tls, c.pageSize)
	if buf == 0 {
		return nil
	}
	// SQLite checks the beginning of pExtra to detect a fresh page.
	extra := libc.Xcalloc(c.tls, 1, c.extraSize)
	if extra == 0 {
		libc.Xfree(c.tls, buf)
		return nil
	}
	stub := libc.Xmalloc(c.tls, types.Size_t(unsafe.Sizeof(sqlitePageStub{})))
	if stub == 0 {
		libc.Xfree(c.tls, extra)
		libc.Xfree(c.tls, buf)
		return nil
	}
	libc.AssignPtrUintptr(stub+unsafe.Offsetof(sqlite3.Tsqlite3_pcache_page{}.FpBuf), buf)
	libc.AssignPtrUintptr(stub+unsafe.Offsetof(sqlite3.Tsqlite3_pcache_page{}.FpExtra), extra)
	libc.AssignPtrUint32(stub+sqlitePageStubKey, key)
	sqlitePageCache.alloc.Add(1)
	return &sqliteCachedPage{stub: stub, buf: buf, extra: extra, key: key}
}

func (c *sqliteCache) pin(p *sqliteCachedPage) {
	if p.lru != nil {
		c.lru.Remove(p.lru)
		p.lru = nil
	}
}

func (c *sqliteCache) remove(p *sqliteCachedPage) {
	c.pin(p)
	delete(c.pages, p.key)
	c.free(p)
}

func (c *sqliteCache) free(p *sqliteCachedPage) {
	libc.Xfree(c.tls, p.buf)
	libc.Xfree(c.tls, p.extra)
	libc.Xfree(c.tls, p.stub)
}

func (c *sqliteCache) evictOldest() bool {
	elem := c.lru.Back()
	if elem == nil {
		return false
	}
	c.remove(elem.Value.(*sqliteCachedPage))
	return true
}

func (c *sqliteCache) trim() {
	if c.target == 0 {
		return
	}
	for len(c.pages) > c.target && c.evictOldest() {
	}
}
