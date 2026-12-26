package segcache

import (
	"context"
	"testing"
)

// checkRoomPublished fails when the published room differs from the room
// computed afresh from the accounting: a change that did not publish.
func checkRoomPublished(t *testing.T, c *Cache, step string) {
	t.Helper()
	limit := c.UsageLimit()
	if got := c.PlaybackUsageLimit(); got != limit {
		t.Fatalf("%s: playback cap %d, usage limit %d", step, got, limit)
	}
	c.mu.Lock()
	want := c.roomLocked(limit)
	c.mu.Unlock()
	if got := c.AdmissibleRoom(); got != want {
		t.Fatalf("%s: published room %d, accounting says %d", step, got, want)
	}
}

func TestAdmissibleRoomFollowsTheAccounting(t *testing.T) {
	ctx := context.Background()
	indexed := func(t *testing.T, budget int64) *Cache {
		c := openT(t, t.TempDir(), budget)
		if err := c.Account(ctx); err != nil {
			t.Fatal(err)
		}
		return c
	}
	// measured is a cache with a file pool on a 1000-byte volume (floor 50,
	// 450 used by others) holding 100 bytes, measured once by admission.
	measured := func(t *testing.T) (*Cache, *fakeVolume) {
		c := indexed(t, 2000)
		vol := &fakeVolume{total: 1000}
		vol.cache = func() int64 { used, _ := c.Usage(); return used }
		vol.other.Store(450)
		c.SetFilePool(&fixedFilePool{})
		c.SetDiskUsage(vol.usage)
		mustPut(t, c, "a", 0, payload("a", 0, 1, 100))
		return c, vol
	}
	measureFloor := func(c *Cache) {
		c.floorCap(func() (int64, error) { used, _ := c.Usage(); return used, nil }, true)
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) *Cache
		want  int64
	}{
		{"before the startup accounting", func(t *testing.T) *Cache {
			c := openT(t, t.TempDir(), 1000)
			mustPut(t, c, "a", 0, payload("a", 0, 1, 100))
			return c
		}, 0},
		{"segments found by the startup accounting", func(t *testing.T) *Cache {
			c := openT(t, t.TempDir(), 1000)
			mustPut(t, c, "a", 0, payload("a", 0, 1, 100))
			mustPut(t, c, "a", 1, payload("a", 1, 1, 150))
			if err := c.Account(ctx); err != nil {
				t.Fatal(err)
			}
			return c
		}, 699},
		{"no limit and nothing measured", func(t *testing.T) *Cache {
			c := indexed(t, 0)
			mustPut(t, c, "a", 0, payload("a", 0, 1, 100))
			return c
		}, 0},
		{"zero free-space cap", func(t *testing.T) *Cache {
			c := indexed(t, 1000)
			c.SetDiskUsage(func() (int64, int64, error) { return 1000, 49, nil })
			if c.UsageLimit() != 0 {
				t.Fatal("expected a zero floor cap")
			}
			return c
		}, 0},
		{"budget less resident segments", func(t *testing.T) *Cache {
			c := indexed(t, 1000)
			mustPut(t, c, "a", 0, payload("a", 0, 1, 100))
			mustPut(t, c, "a", 1, payload("a", 1, 1, 200))
			return c
		}, 649},
		{"replacing a segment counts it once", func(t *testing.T) *Cache {
			c := indexed(t, 1000)
			mustPut(t, c, "a", 0, payload("a", 0, 1, 100))
			mustPut(t, c, "a", 0, payload("a", 0, 2, 300))
			return c
		}, 649},
		{"eviction candidates earn no credit", func(t *testing.T) *Cache {
			c := indexed(t, 1000)
			for i := range 9 {
				mustPut(t, c, "old", i, payload("old", i, 1, 100))
			}
			return c
		}, 49},
		{"a removed release gives its room back", func(t *testing.T) *Cache {
			c := indexed(t, 1000)
			mustPut(t, c, "a", 0, payload("a", 0, 1, 300))
			mustPut(t, c, "b", 0, payload("b", 0, 1, 200))
			if err := c.Remove("a"); err != nil {
				t.Fatal(err)
			}
			return c
		}, 749},
		{"a lower budget", func(t *testing.T) *Cache {
			c := indexed(t, 1000)
			mustPut(t, c, "a", 0, payload("a", 0, 1, 300))
			c.SetBudget(500)
			return c
		}, 174},
		{"floor on but not measured yet", func(t *testing.T) *Cache {
			c := indexed(t, 1000)
			c.mu.Lock()
			c.floorEnabled, c.floorOKSnap = true, false
			c.publishRoomLocked()
			c.mu.Unlock()
			return c
		}, 0},
		{"floor binds below the budget watermark", func(t *testing.T) *Cache {
			c, _ := measured(t) // cap 500, 100 used
			return c
		}, 374},
		{"budget watermark binds below the floor cap", func(t *testing.T) *Cache {
			c, _ := measured(t)
			c.SetBudget(510) // watermark 484, cap 500, 100 used
			return c
		}, 383},
		{"measured floor without a budget", func(t *testing.T) *Cache {
			c := indexed(t, 0)
			vol := &fakeVolume{total: 1000} // floor 50
			vol.cache = func() int64 { used, _ := c.Usage(); return used }
			vol.other.Store(450)
			mustPut(t, c, "a", 0, payload("a", 0, 1, 100))
			c.SetDiskUsage(vol.usage)
			c.evict() // measures: cap = 100 + 450 free - 50 = 500
			return c
		}, 374},
		{"a failed admission measurement is unknown until a good one", func(t *testing.T) *Cache {
			c := indexed(t, 0)
			vol := &fakeVolume{total: 1000} // floor 50
			vol.cache = func() int64 { used, _ := c.Usage(); return used }
			vol.other.Store(450)
			c.SetFilePool(&fixedFilePool{})
			c.SetDiskUsage(vol.usage)
			mustPut(t, c, "a", 0, payload("a", 0, 1, 100)) // measures 500
			if got := c.AdmissibleRoom(); got != 374 {
				t.Fatalf("room after a good measurement %d, want 374", got)
			}
			vol.fail.Store(true)
			if _, err := c.PrepareFileRoom(1); err == nil {
				t.Fatal("fixture: the measurement did not fail")
			}
			return c
		}, 0},
		{"a good measurement after a failed one", func(t *testing.T) *Cache {
			c := indexed(t, 0)
			vol := &fakeVolume{total: 1000}
			vol.cache = func() int64 { used, _ := c.Usage(); return used }
			vol.other.Store(450)
			c.SetFilePool(&fixedFilePool{})
			c.SetDiskUsage(vol.usage)
			vol.fail.Store(true)
			_, _ = c.PrepareFileRoom(1)
			vol.fail.Store(false)
			mustPut(t, c, "a", 0, payload("a", 0, 1, 100))
			return c
		}, 374},
		{"a failed floor measurement hides the last admission sample", func(t *testing.T) *Cache {
			c, vol := measured(t)
			vol.fail.Store(true)
			measureFloor(c)
			return c
		}, 0},
		{"a good floor measurement after a failed one", func(t *testing.T) *Cache {
			c, vol := measured(t)
			vol.fail.Store(true)
			measureFloor(c)
			vol.fail.Store(false)
			measureFloor(c) // cap = 100 + 450 free - 50 = 500
			return c
		}, 374},
		{"a failed admission measurement hides a good floor sample", func(t *testing.T) *Cache {
			c, vol := measured(t)
			measureFloor(c)
			vol.fail.Store(true)
			if _, err := c.PrepareFileRoom(1); err == nil {
				t.Fatal("fixture: the measurement did not fail")
			}
			return c
		}, 0},
		{"admitted whole-file bytes count at once", func(t *testing.T) *Cache {
			c := indexed(t, 1000)
			pool := &fixedFilePool{accounted: 200}
			c.SetFilePool(pool)
			if err := c.MakeFileRoom(200, 0, 300, nil); err != nil {
				t.Fatal(err)
			}
			return c
		}, 449},
		{"whole files on a separate volume still count against the floor", func(t *testing.T) *Cache {
			c := indexed(t, 2000)
			vol := &fakeVolume{total: 1000}
			vol.other.Store(450)
			vol.cache = func() int64 { return 0 }
			c.SetDiskUsage(vol.usage)
			c.SetFileDiskUsage(func() (int64, int64, error) { return 2000, 1800, nil })
			c.SetFilePool(&fixedFilePool{accounted: 200})
			if err := c.MakeFileRoom(200, 0, 0, nil); err != nil {
				t.Fatal(err)
			}
			return c
		}, 274},
		{"cache off", func(t *testing.T) *Cache {
			c := indexed(t, 1000)
			c.SetPolicy(Policy{Mode: "off"})
			return c
		}, 0},
		{"closed", func(t *testing.T) *Cache {
			c := indexed(t, 1000)
			_ = c.Close()
			return c
		}, 0},
		{"file pool before its first admission", func(t *testing.T) *Cache {
			c := indexed(t, 1000)
			c.SetFilePool(&fixedFilePool{accounted: 400})
			c.mu.Lock()
			c.filesKnown = false // as before any admission
			c.publishRoomLocked()
			c.mu.Unlock()
			return c
		}, 0},
		{"file pool: whole files count", func(t *testing.T) *Cache {
			c := indexed(t, 1000)
			c.SetFilePool(&fixedFilePool{accounted: 400})
			mustPut(t, c, "a", 0, payload("a", 0, 1, 100))
			return c
		}, 449},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.setup(t)
			checkRoomPublished(t, c, "end")
			if got := c.AdmissibleRoom(); got != tc.want {
				t.Fatalf("room %d, want %d", got, tc.want)
			}
		})
	}
}

// A segment write in flight holds its reservation against the room until
// it lands, and a shared cache reports no room.
func TestAdmissibleRoomCountsReservationsAndSkipsSharedCaches(t *testing.T) {
	c := openT(t, t.TempDir(), 1000)
	if err := c.Account(context.Background()); err != nil {
		t.Fatal(err)
	}
	pool := &fixedFilePool{accounted: 100}
	c.SetFilePool(pool)
	lease, err := c.reserveSegment(pool, 300)
	if err != nil {
		t.Fatal(err)
	}
	checkRoomPublished(t, c, "reserved")
	if got := c.AdmissibleRoom(); got != 549 {
		t.Fatalf("room with 300 reserved and 100 in files: %d, want 549", got)
	}
	c.endReservation(lease, 300)
	checkRoomPublished(t, c, "released")
	if got := c.AdmissibleRoom(); got != 849 {
		t.Fatalf("room after the reservation ended: %d, want 849", got)
	}

	if got := (&Cache{shared: &sharedCache{fallback: c}}).AdmissibleRoom(); got != 849 {
		t.Fatalf("fallback room %d", got)
	}
	shared, _ := openSharedT(t, t.TempDir(), 1000, "node-a")
	checkRoomPublished(t, shared, "shared before first write")
	mustPut(t, shared, "a", 0, payload("a", 0, 1, 100))
	if got := shared.AdmissibleRoom(); got != 0 {
		t.Fatalf("shared cache room %d, want 0 (unknown)", got)
	}
}

// Writes past the hard watermark drop entries whose files wait for unlink;
// those bytes are still on the volume and stay out of the room until gone.
func TestAdmissibleRoomCountsPendingUnlinks(t *testing.T) {
	c := openT(t, t.TempDir(), 1000)
	if err := c.Account(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.roomUnlinkBytes = 250
	c.publishRoomLocked()
	c.mu.Unlock()
	mustPut(t, c, "a", 0, payload("a", 0, 1, 100))
	checkRoomPublished(t, c, "put")
	if got := c.AdmissibleRoom(); got != 599 {
		t.Fatalf("room %d, want 599", got)
	}
}

func TestAdmissibleRoomWaitsForLocalEvictionUnlink(t *testing.T) {
	c := openT(t, t.TempDir(), 1000)
	if err := c.Account(context.Background()); err != nil {
		t.Fatal(err)
	}
	mustPut(t, c, "old", 0, payload("old", 0, 1, 100))
	base := c.AdmissibleRoom()
	var during, pending int64
	c.mu.Lock()
	c.beforeUnlink = func() {
		during = c.AdmissibleRoom()
		pending = c.pendingSegmentUnlinks()
	}
	c.mu.Unlock()
	c.evictMu.Lock()
	bytes, err := c.evictLocalTarget(false, false, 100, c.now())
	c.evictMu.Unlock()
	if err != nil || bytes != 100 {
		t.Fatalf("evicted %d bytes: %v", bytes, err)
	}
	if during != base || pending != 0 {
		t.Fatalf("before unlink: room = %d, want %d; admission pending = %d, want 0", during, base, pending)
	}
	if got := c.AdmissibleRoom(); got != base+100 {
		t.Fatalf("after unlink: room = %d, want %d", got, base+100)
	}
}

// A failed volume or usage measurement makes the room unknown and changes
// nothing UsageLimit reads: the 500-byte admission sample still caps it.
func TestFailedMeasurementLeavesTheUsageLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(t *testing.T, c *Cache)
	}{
		{"admission measurement", func(t *testing.T, c *Cache) {
			if _, err := c.PrepareFileRoom(1); err == nil {
				t.Fatal("fixture: the measurement did not fail")
			}
		}},
		{"free-space measurement", func(t *testing.T, c *Cache) {
			c.floorCap(func() (int64, error) { used, _ := c.Usage(); return used, nil }, true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := openT(t, t.TempDir(), 2000)
			if err := c.Account(context.Background()); err != nil {
				t.Fatal(err)
			}
			vol := &fakeVolume{total: 1000}
			vol.cache = func() int64 { used, _ := c.Usage(); return used }
			vol.other.Store(450)
			c.SetFilePool(&fixedFilePool{})
			c.SetDiskUsage(vol.usage)
			mustPut(t, c, "a", 0, payload("a", 0, 1, 100)) // measures 500
			if got := c.UsageLimit(); got != 500 {
				t.Fatalf("fixture: limit %d, want the 500-byte sample", got)
			}
			vol.fail.Store(true)
			tc.fail(t, c)
			vol.fail.Store(false)
			measure := func() { c.floorCap(func() (int64, error) { return 100, nil }, true) }
			admit := func() {
				if _, err := c.PrepareFileRoom(1); err != nil {
					t.Fatal(err)
				}
			}
			other, recoverSample := measure, admit
			if tc.name == "free-space measurement" {
				other, recoverSample = admit, measure
			}
			other()
			checkRoomPublished(t, c, "failed")
			if got := c.AdmissibleRoom(); got != 0 {
				t.Errorf("room after a failed measurement %d, want 0", got)
			}
			if got := c.UsageLimit(); got != 500 {
				t.Errorf("limit after a failed measurement %d, want 500 as before", got)
			}
			recoverSample()
			if got := c.AdmissibleRoom(); got != 374 {
				t.Errorf("after recovery got %d", got)
			}
		})
	}
}

func TestAdmissibleRoomStopsBeforeEviction(t *testing.T) {
	c := openT(t, t.TempDir(), 1000)
	if err := c.Account(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ used, want int64 }{{900, 49}, {949, 0}, {950, 0}, {951, 0}} {
		c.mu.Lock()
		c.segmentReserved = tc.used
		c.publishRoomLocked()
		c.mu.Unlock()
		if got := c.AdmissibleRoom(); got != tc.want || c.UsageLimit() != 1000 {
			t.Errorf("reserved %d: room %d, want %d, limit %d", tc.used, got, tc.want, c.UsageLimit())
		}
	}
}
