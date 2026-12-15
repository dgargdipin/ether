package ramcache

import (
	"bytes"
	"testing"
	"time"
)

func TestCacheEvictsUnderPressure(t *testing.T) {
	c := New()
	t.Cleanup(c.Close)
	headroom := int64(4096)
	c.budget = func() (int64, int64) { return 4096, headroom }
	debrid := Key{Kind: Debrid, ID: "title", Index: 1}
	usenet := Key{Kind: Usenet, ID: "title", Index: 1}
	content := bytes.Repeat([]byte{1}, 1024)
	c.Put(debrid, content, int64(len(content)))
	if c.Get(debrid) != nil {
		t.Fatal("cache retained data while disabled")
	}
	c.SetBudget(8192)
	c.Put(debrid, content, int64(len(content)))
	c.Put(usenet, content, int64(len(content)))
	if c.Get(debrid) == nil {
		t.Fatal("source data was not retained")
	}

	before := c.Stats()
	if before.LimitBytes != 4096 {
		t.Fatalf("budget did not respect the maximum: %+v", before)
	}
	c.mu.Lock()
	headroom = -1000
	c.nextCheck = time.Time{}
	c.mu.Unlock()
	stats := c.Stats()
	if stats.RequestedBytes != 8192 || stats.LimitBytes != before.UsedBytes-1000 || c.Get(usenet) != nil || c.Get(debrid) == nil {
		t.Fatalf("pressure did not clamp budget and evict the oldest entry: %+v", stats)
	}

	c.SetBudget(0)
	if c.Get(debrid) != nil || c.Stats().UsedBytes != 0 {
		t.Fatal("turning off the cache did not release retained data")
	}
}

func TestLoadReservesBeforeReading(t *testing.T) {
	c := New()
	t.Cleanup(c.Close)
	c.budget = func() (int64, int64) { return 1024, 1024 }
	c.SetBudget(1024)
	k := Key{Kind: Transcode, ID: "init.mp4"}
	c.Load(k, 1024, func([]byte) error {
		t.Fatal("read started without room in the cache")
		return nil
	})
	want := []byte("init")
	got := c.Load(k, int64(len(want)), func(buf []byte) error {
		copy(buf, want)
		return nil
	})
	if !bytes.Equal(got, want) {
		t.Fatalf("loaded %q, want %q", got, want)
	}
	c.Load(k, int64(len(want)), func([]byte) error {
		t.Fatal("cache hit tried to read the file again")
		return nil
	})
}
