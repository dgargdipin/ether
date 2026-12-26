package tmdb

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestRespCacheEvictsLeastRecentlyUsedByCount(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	c := newRespCache(3, 1<<20)
	for _, k := range []string{"a", "b", "c"} {
		c.put(k, cacheEntry{body: []byte(k), expires: now.Add(time.Minute)}, now)
	}
	c.get("a") // a is now most recent; b is the LRU
	c.put("d", cacheEntry{body: []byte("d"), expires: now.Add(time.Minute)}, now)
	if c.len() != 3 {
		t.Fatalf("len = %d, want 3", c.len())
	}
	if _, ok := c.get("b"); ok {
		t.Fatal("LRU entry b survived")
	}
	for _, k := range []string{"a", "c", "d"} {
		if _, ok := c.get(k); !ok {
			t.Fatalf("%s evicted", k)
		}
	}
}

func TestRespCacheEnforcesByteBudget(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	body := make([]byte, 1000)
	per := itemSize("k00", cacheEntry{body: body})
	c := newRespCache(1000, 5*per)
	for i := 0; i < 20; i++ {
		c.put(fmt.Sprintf("k%02d", i), cacheEntry{body: body}, now)
	}
	if c.len() != 5 || c.lru.Cost() != 5*per {
		t.Fatalf("len=%d bytes=%d, want 5 and %d", c.len(), c.lru.Cost(), 5*per)
	}
	// Replacing an entry must not double count it.
	c.put("k19", cacheEntry{body: body}, now)
	if c.lru.Cost() != 5*per {
		t.Fatalf("bytes after replace = %d", c.lru.Cost())
	}
	// An entry larger than the budget is not cached.
	c.put("huge", cacheEntry{body: make([]byte, 6*per)}, now)
	if _, ok := c.get("huge"); ok || c.len() != 5 {
		t.Fatal("oversized entry cached")
	}
}

func TestRespCacheSweepsLongExpiredEntries(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	c := newRespCache(100, 1<<20)
	c.put("ancient", cacheEntry{expires: now.Add(-memoryStale - time.Minute)}, now)
	c.put("stale", cacheEntry{etag: `"x"`, expires: now.Add(-memoryStale / 2)}, now)
	// Within the sweep interval nothing is swept.
	c.put("fresh", cacheEntry{expires: now.Add(time.Hour)}, now.Add(time.Minute))
	if c.len() != 3 {
		t.Fatalf("len = %d, want 3", c.len())
	}
	c.put("fresh2", cacheEntry{expires: now.Add(time.Hour)}, now.Add(sweepInterval+time.Minute))
	if _, ok := c.get("ancient"); ok {
		t.Fatal("entry expired beyond memoryStale survived the sweep")
	}
	if _, ok := c.get("stale"); !ok {
		t.Fatal("recently expired entry must be kept for ETag revalidation")
	}
}

// A response nothing asked for in over an hour leaves memory. The copy on
// disk still answers for it: the next request is a revalidation, as before.
func TestOldResponsesLeaveMemoryNotDisk(t *testing.T) {
	var full, revalidated atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			revalidated.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		full.Add(1)
		w.Header().Set("ETag", `"v1"`)
		fmt.Fprint(w, `{"genres":[{"id":28,"name":"Action"}]}`)
	}))
	defer srv.Close()
	dir := t.TempDir()
	read := func(c *Client) {
		t.Helper()
		var out struct{ Genres []struct{ Name string } }
		if err := c.getJSON(t.Context(), "/genre/movie/list", nil, &out); err != nil || len(out.Genres) != 1 {
			t.Fatalf("%+v, %v", out, err)
		}
	}
	recent := testClient(t, srv, "k", WithCacheDir(t.TempDir()), WithCacheTTL(-memoryStale/2))
	read(recent)
	recent.DropStale()
	if recent.cache.len() != 1 {
		t.Fatal("a response went before its hour was over")
	}
	c := testClient(t, srv, "k", WithCacheDir(dir), WithCacheTTL(-memoryStale-time.Minute))
	read(c)
	c.disk.queueMu.Lock()
	written := c.disk.idle
	c.disk.queueMu.Unlock()
	if written != nil {
		<-written
	}
	c.DropStale()
	if n := c.cache.len(); n != 0 {
		t.Fatalf("%d responses older than an hour are still in memory", n)
	}
	full.Store(0)
	read(c)
	if full.Load() != 0 || revalidated.Load() != 1 {
		t.Fatalf("the next request fetched the body %d times and revalidated %d times, want the copy on disk", full.Load(), revalidated.Load())
	}
}
