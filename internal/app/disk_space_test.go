package app

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/segcache"
)

func TestDiskProblemsSeparateReclaimableCacheAndDataPressure(t *testing.T) {
	a, _ := newSystemEventsTestApp(t)
	a.opts.DataDir = t.TempDir()
	cache, err := segcache.Open(filepath.Join(a.opts.DataDir, "cache"), 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	if err := cache.Put("release", 0, make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	if err := cache.Account(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.cache = cache

	h := a.ensureSystemEvents()
	free := int64(150)
	var offline bool
	h.diskFunc = func(string) (int64, int64, error) {
		if offline {
			return 0, 0, errors.New("volume unavailable")
		}
		return 4000, free, nil
	}
	check := func(low, protected bool) {
		t.Helper()
		a.checkDiskSpace(context.Background())
		if h.diskLow["data"] != low || h.diskProtected["data"] != protected || h.diskLow["cache"] {
			t.Fatalf("disk problems = %v, protected = %v, want one data state low=%t protected=%t", h.diskLow, h.diskProtected, low, protected)
		}
	}
	check(false, false)
	if err := cache.Pin("release", "owner"); err != nil {
		t.Fatal(err)
	}
	check(true, true)
	cache.SetBudget(90)
	free = 300
	check(false, false) // Protected bytes alone may exceed the budget.
	free = 50
	check(true, false)
	free = 210 // Above the 200-byte floor, within the recovery margin.
	check(true, false)
	offline = true
	check(false, false) // Volume reachability has its own Problem.
}

func TestCheckDiskSpaceReclaimsFreshWithinFloorWindow(t *testing.T) {
	a, _ := newSystemEventsTestApp(t)
	a.opts.DataDir = t.TempDir()
	cache, err := segcache.Open(filepath.Join(a.opts.DataDir, "cache"), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	for i := 0; i < 3; i++ {
		if err := cache.Put("release", i, make([]byte, 1000)); err != nil {
			t.Fatal(err)
		}
	}
	if err := cache.Account(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.cache = cache

	const total = int64(10000) // floor: 500 bytes
	var other atomic.Int64
	disk := func() (int64, int64, error) {
		used, _ := cache.Usage()
		return total, total - other.Load() - used, nil
	}
	// Prime a healthy reading on the cache immediately before the volume fills.
	cache.SetDiskUsage(disk)
	other.Store(6700) // 10000 - 6700 - 3000 = 300 free (200 short of the 500-byte floor)

	h := a.ensureSystemEvents()
	h.diskFunc = func(string) (int64, int64, error) { return disk() }
	a.checkDiskSpace(context.Background())

	if used, _ := cache.Usage(); used != 2000 {
		t.Fatalf("cache usage after detector trim = %d, want 2000", used)
	}
	if _, free, _ := disk(); free != 1300 {
		t.Fatalf("free bytes after detector trim = %d, want 1300", free)
	}
	if h.diskLow["data"] || h.diskLow["cache"] {
		t.Fatalf("unexpected disk problem after reclamation: %v", h.diskLow)
	}
}
