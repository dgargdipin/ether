package discovery

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func waitForLocalized(t *testing.T, d *Features, title *core.Title) *core.Title {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if out := d.CachedLocalized(title, "fr"); out != nil {
			return out
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("title %d was never localized", title.Key)
	return nil
}

func TestLocalizedArtworkSurvivesALargeHome(t *testing.T) {
	d := &Features{Localize: func(_ context.Context, in *core.Title, _ string) (*core.Title, error) {
		out := *in
		out.LogoPath = "/fr" + in.LogoPath
		return &out, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	titles := make([]core.Title, 1500)
	for n := range titles {
		titles[n] = core.Title{Key: core.MovieKey(int64(n + 1)), Type: core.TypeMovie, LogoPath: "/en.png"}
		d.CachedLocalized(&titles[n], "fr")
	}
	for n := range titles {
		waitForLocalized(t, d, &titles[n])
	}
	for open := range 5 {
		for n := range titles {
			if out := d.CachedLocalized(&titles[n], "fr"); out == nil || out.LogoPath != "/fr/en.png" {
				t.Fatalf("open %d: title %d lost its localized logo: %+v", open, n, out)
			}
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.queue != nil || len(d.pending) != 0 {
		t.Fatalf("a drained queue kept %d jobs and %d pending keys", len(d.queue), len(d.pending))
	}
}

// homeTitle is a title with text of the usual length.
func homeTitle(n int) core.Title {
	return core.Title{
		Key: core.MovieKey(int64(n + 1)), Type: core.TypeMovie, Title: fmt.Sprintf("A title of usual length %d", n),
		Summary: strings.Repeat("s", 300) + strconv.Itoa(n), Tagline: strings.Repeat("t", 50) + strconv.Itoa(n),
		PosterPath: fmt.Sprintf("/poster%026d.jpg", n), BackdropPath: fmt.Sprintf("/backdrop%024d.jpg", n), LogoPath: fmt.Sprintf("/logo%028d.png", n),
	}
}

func homeEntry(n int) (discoveryKey, discoveryEntry) {
	title, local := homeTitle(n), homeTitle(n)
	fields := localizationFields(&local)
	return discoveryKey{item: title.Key, mediaType: title.Type, locale: "fr", fields: localizationFields(&title)}, discoveryEntry{text: &fields, at: time.Now()}
}

func heapInUse() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func TestDiscoveryCacheRetainsWhatItCharges(t *testing.T) {
	d := &Features{}
	d.init()
	before := heapInUse()
	for n := range 20000 {
		d.store(homeEntry(n))
	}
	held := int64(heapInUse() - before)
	t.Logf("%d titles, %d bytes charged, %d bytes held", d.cache.Len(), d.cache.Cost(), held)
	if d.cache.Cost() > discoveryCacheMax || d.cache.Len() < 4096 {
		t.Fatalf("cache holds %d titles for %d bytes", d.cache.Len(), d.cache.Cost())
	}
	if held > discoveryCacheMax*5/4 {
		t.Fatalf("cache charges %d bytes but holds %d", d.cache.Cost(), held)
	}
	runtime.KeepAlive(d)
}

func TestDiscoveryCacheFollowsAvailableMemory(t *testing.T) {
	previous := debug.SetMemoryLimit(256 << 20)
	defer debug.SetMemoryLimit(previous)
	d := &Features{}
	d.init()
	for n := range 8192 {
		d.store(homeEntry(n))
	}
	t.Logf("256 MB limit: %d titles, %d bytes", d.cache.Len(), d.cache.Cost())
	if d.cache.Cost() > 4<<20 || d.cache.Len() < 1500 {
		t.Fatalf("cache holds %d titles for %d bytes", d.cache.Len(), d.cache.Cost())
	}
}

func TestDiscoveryCacheTrimsWhenFreeMemoryDrops(t *testing.T) {
	d := &Features{}
	d.init()
	first, firstEntry := homeEntry(0)
	second, secondEntry := homeEntry(1)
	d.store(first, firstEntry)
	d.store(second, secondEntry)
	d.cache.Get(first)

	d.resizeCache(64 * discoveryCost(first, firstEntry))
	if _, ok := d.cache.Peek(first); !ok || d.cache.Len() != 1 {
		t.Fatalf("cache should retain only the most recently read entry, got %d entries", d.cache.Len())
	}
	d.resizeCache(0)
	d.store(second, secondEntry)
	if d.cache.Len() != 0 {
		t.Fatal("no free headroom should leave the cache empty")
	}
	d.resizeCache(64 * discoveryCost(second, secondEntry))
	d.store(second, secondEntry)
	if _, ok := d.cache.Peek(second); !ok {
		t.Fatal("cache did not resume retaining entries when headroom returned")
	}
}

func TestDiscoveryQueueGrowsOnDemand(t *testing.T) {
	d := &Features{}
	d.init()
	if cap(d.queue) != 0 {
		t.Fatalf("an idle queue reserves %d slots", cap(d.queue))
	}
	before := heapInUse()
	for n := range discoveryQueueJobs + 500 {
		title := homeTitle(n)
		d.CachedLocalized(&title, "fr")
	}
	t.Logf("full queue: %d jobs, %d bytes held", len(d.queue), int64(heapInUse()-before))
	if len(d.queue) != discoveryQueueJobs {
		t.Fatalf("queue holds %d jobs", len(d.queue))
	}
	for d.next() != nil {
	}
	if d.queue != nil || len(d.pending) != 1 {
		t.Fatalf("a drained queue kept memory: %d slots, %d pending keys", cap(d.queue), len(d.pending))
	}
	t.Logf("drained queue: %d bytes held", int64(heapInUse()-before))
	runtime.KeepAlive(d)
}

func BenchmarkDiscoveryStoreFull(b *testing.B) {
	d := &Features{}
	d.init()
	for n := range 20000 {
		d.store(homeEntry(n))
	}
	keys, entries := make([]discoveryKey, 20000), make([]discoveryEntry, 20000)
	for n := range keys {
		keys[n], entries[n] = homeEntry(20000 + n)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for n := range b.N {
		d.store(keys[n%len(keys)], entries[n%len(keys)])
	}
}

func BenchmarkCachedLocalizedHome(b *testing.B) {
	d := &Features{}
	d.init()
	titles := make([]core.Title, 1500)
	for n := range titles {
		titles[n] = homeTitle(n)
		d.CachedLocalized(&titles[n], "fr")
	}
	for job := d.next(); job != nil; job = d.next() {
		fields := job.key.fields
		d.store(job.key, discoveryEntry{text: &fields, at: time.Now()})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for n := range titles {
			if d.CachedLocalized(&titles[n], "fr") == nil {
				b.Fatal("localized title dropped")
			}
		}
	}
}

func TestLocalizedArtworkOutlivesAFailedRefresh(t *testing.T) {
	var calls atomic.Int32
	d := &Features{Localize: func(_ context.Context, in *core.Title, _ string) (*core.Title, error) {
		out := *in
		if calls.Add(1) > 1 {
			return &out, errors.New("provider unavailable")
		}
		out.LogoPath = "/fr.png"
		return &out, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	title := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, LogoPath: "/en.png"}
	waitForLocalized(t, d, &title)
	aged := map[discoveryKey]discoveryEntry{}
	d.mu.Lock()
	for key, entry := range d.cache.All() {
		entry.at = time.Now().Add(-7 * time.Hour)
		aged[key] = entry
	}
	for key, entry := range aged {
		d.cache.Add(key, entry)
	}
	d.mu.Unlock()
	d.CachedLocalized(&title, "fr")
	for deadline := time.Now().Add(5 * time.Second); calls.Load() < 2 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if out := d.CachedLocalized(&title, "fr"); out == nil || out.LogoPath != "/fr.png" {
		t.Fatalf("a failed refresh dropped the localized logo: %+v", out)
	}
}
