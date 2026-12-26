package stream

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// At 32 KiB/s ordinary depth is 2 MiB. The readers share one 6 MiB
// lead and split the extension room with one other playing file.
func TestReadAheadLeadSameFile(t *testing.T) {
	for _, tc := range []struct {
		name     string
		distance int64
	}{
		{"eight seconds", playPart}, {"96 seconds", 3 << 20}, {"past lead", 8 << 20}, {"seek", 18 << 20},
	} {
		for _, budget := range []struct {
			name       string
			room, want int64
		}{
			{"ordinary", 0, 2 << 20}, {"ample", 16 << 20, 6 << 20}, {"short", 4 << 20, 4 << 20},
		} {
			for _, mode := range []string{"batch", "rolling"} {
				t.Run(tc.name+"/"+budget.name+"/"+mode, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						checkSharedReaders(t, mode, tc.distance, budget.room, budget.want)
					})
				})
			}
		}
	}
}

func checkSharedReaders(t *testing.T, mode string, distance, room, want int64) {
	const name = "shared.mkv"
	const front = 22 << 20
	f := &stallFetcher{fakeFetcher: newFakeFetcher(), release: make(chan struct{})}
	cache := &fillingCache{}
	engine := playEngine
	if mode == "rolling" {
		engine = rollingEngine
	}
	e := engine(t, f, cache)
	e.UpdatePlaybackReadAhead(64 * time.Second)
	doc := post(t, f.fakeFetcher, playPart, postFile{name: name, data: mkvBytes(42, 30<<20)})
	s := openSource(t, e, name, doc).(*source)
	read := func(off int64) {
		t.Helper()
		time.Sleep(time.Nanosecond)
		if _, err := s.ReadAt(make([]byte, playPart), off); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
	}
	back := int64(front) - distance
	read(front - 2*playPart)
	read(front - playPart)
	leader := s.cursors[0]
	middle := int64(front) - distance/2
	read(middle - 2*playPart)
	read(middle - playPart)
	read(back - 2*playPart)
	read(back - playPart)
	follower := s.cursors[len(s.cursors)-1]
	separate := distance > backSlack
	if (leader != follower) != separate || separate && len(s.cursors) != 3 {
		t.Fatalf("got %d cursors", len(s.cursors))
	}
	read(front - playPart)
	f.resetCounts()
	cache.room.Store(room)
	coveredSource(e)
	if room > 0 {
		s.SetReadAheadLead(front, 6<<20)
	}
	s.SetPlaybackRate(32 << 10)
	synctest.Wait()
	if f.stalled.Load() == 0 {
		t.Fatal("fill did not start")
	}
	// With ordinary depth the 96-second group already has the
	// followers' entire targets in the three near windows.
	stalled := true
	for _, off := range []int64{back, middle, front} {
		before := f.canceled.Load()
		read(off - playPart)
		time.Sleep(playReplan)
		synctest.Wait()
		wantCancel := stalled && separate
		stalled = !(room == 0 && distance == 3<<20 && off != front)
		if (f.canceled.Load() > before) != wantCancel || (f.stalled.Load() > 0) != stalled {
			t.Fatalf("flip to %d: canceled %d, stalled %d", off, f.canceled.Load()-before, f.stalled.Load())
		}
	}
	close(f.release)
	synctest.Wait()
	if leader.playNext != front+want {
		t.Fatalf("leader covered %d beyond reader, want %d", leader.playNext-front, want)
	}
	if separate && follower.playNext > front+1<<20 {
		t.Fatalf("follower credited %d", follower.playNext)
	}
	// Let the last reader catch up, including the bytes filled by
	// the leader. Drop hot buffers to make any second fetch visible.
	e.hot.dropRelease(s.rel.digest)
	for off := back; off < front+want; off += playPart {
		if off < front+1<<20 {
			read(off)
			continue
		}
		id := postID(name, int(off/playPart)+1)
		if f.laneCalls(id, core.PriorityPrefetch) != 1 {
			t.Fatalf("article %s not filled once", id)
		}
		read(off)
		if got := f.calls(id); got != 1 {
			t.Fatalf("article %s fetched %d times", id, got)
		}
	}
}
