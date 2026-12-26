package stream

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/ramcache"
)

// TestCloseRacingReadAhead closes sources while sequential readers keep
// scheduling read-ahead. Read-ahead must never start a fetch goroutine after
// Close has begun waiting for them (a WaitGroup Add racing Wait, and work
// outliving the source's release reference).
func TestCloseRacingReadAhead(t *testing.T) {
	f := newFakeFetcher()
	f.latency = time.Millisecond
	data := mkvBytes(31, 2_000_000)
	doc := post(t, f, 50_000, postFile{name: "race.mkv", data: data})
	e := newTestEngine(t, f, nil, Options{ReadAheadMin: 400_000, ReadAheadMax: 1_000_000, ReadAheadParallel: 4})
	for round := 0; round < 40; round++ {
		src, err := e.Open(context.Background(), "race", doc)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for r := 0; r < 4; r++ {
			wg.Add(1)
			go func(r int) {
				defer wg.Done()
				buf := make([]byte, 16<<10)
				off := int64(r) * 400_000
				for i := 0; i < 50; i++ {
					if _, err := src.ReadAt(buf, off); err != nil {
						return
					}
					off += int64(len(buf))
				}
			}(r)
		}
		time.Sleep(time.Duration(round%5) * time.Millisecond)
		_ = src.Close()
		wg.Wait()
	}
	if n := e.Stats().ActiveSources; n != 0 {
		t.Fatalf("%d sources still active", n)
	}
}

// TestScheduleAfterCloseStartsNothing covers a reader that passed
// readAhead's closed check just before Close: its schedule call must not
// start read-ahead once Close has run.
func TestScheduleAfterCloseStartsNothing(t *testing.T) {
	f := newFakeFetcher()
	data := mkvBytes(32, 1_000_000)
	doc := post(t, f, 50_000, postFile{name: "late.mkv", data: data})
	e := newTestEngine(t, f, nil, Options{})
	ms, err := e.Open(context.Background(), "late", doc)
	if err != nil {
		t.Fatal(err)
	}
	s := ms.(*source)
	_ = s.Close()
	// Open left part 1 in the hot buffer; scheduling must stop at part 2
	// (50 000) instead of starting workers for the rest of the window.
	if got := s.schedule(0, s.plan.size); got > 50_000 {
		t.Fatalf("schedule after Close scheduled up to %d, want at most 50000", got)
	}
	if n := len(s.raSem); n != 0 {
		t.Fatalf("%d read-ahead slots taken after Close", n)
	}
}

// TestTrimDropsHotSegmentsBeforeReacquire: trimming a release drops its hot
// segments before acquire returns, so a later re-open of the same NZB
// (same digest) never has its fresh segments evicted by a stale drop.
func TestTrimDropsHotSegmentsBeforeReacquire(t *testing.T) {
	f := newFakeFetcher()
	e := newTestEngine(t, f, nil, Options{MaxReleases: 1})
	docA := post(t, f, 1000, postFile{name: "a.mkv", data: mkvBytes(41, 5000)})
	docB := post(t, f, 1000, postFile{name: "b.mkv", data: mkvBytes(42, 5000)})
	srcA := openSource(t, e, "a", docA)
	digestA := srcA.(*source).rel.digest
	_ = srcA.Close()
	// Open can return as soon as the article is decoded. Join its flight,
	// which still owns a release reference through cache publication.
	e.wg.Wait()
	relB, err := e.acquire(docB)
	if err != nil {
		t.Fatal(err)
	}
	defer e.release(relB)
	e.mu.Lock()
	stillRetained := e.releases[digestA] != nil
	e.mu.Unlock()
	if stillRetained {
		t.Fatal("release A was not trimmed")
	}
	e.hot.mu.Lock()
	defer e.hot.mu.Unlock()
	for k := range e.hot.items {
		if k.rel == digestA {
			t.Fatalf("hot segment %d of the trimmed release still cached after acquire returned", k.seg)
		}
	}
}

func TestTrimClosesCachePublicationForOldRelease(t *testing.T) {
	f := newFakeFetcher()
	cache := &memSegmentCache{}
	e := newTestEngine(t, f, cache, Options{MaxReleases: 1})
	docA := post(t, f, 1000, postFile{name: "a.mkv", data: mkvBytes(41, 5000)})
	docB := post(t, f, 1000, postFile{name: "b.mkv", data: mkvBytes(42, 5000)})
	acquire := func(doc []byte, id string) *release {
		t.Helper()
		rel, err := e.acquire(doc, id)
		if err != nil {
			t.Fatal(err)
		}
		return rel
	}

	old := acquire(docA, "a")
	other := func() *release {
		if !e.beginCacheWrite(old, "a") {
			t.Fatal("disk write refused for the current release")
		}
		defer e.endCacheWrite(old, "a")
		e.release(old)

		rel := acquire(docB, "b")
		e.mu.Lock()
		retained := e.releases[old.digest] != nil
		e.mu.Unlock()
		if !retained {
			t.Fatal("release trimmed with a disk write in progress")
		}
		return rel
	}()
	e.release(other)

	fresh := acquire(docA, "a")
	defer e.release(fresh)
	if fresh == old {
		t.Fatal("release was not rebuilt after the writer finished")
	}
	if e.beginCacheWrite(old, "a") {
		e.endCacheWrite(old, "a")
		t.Fatal("disk write admitted for a trimmed release")
	}
	if !e.beginCacheWrite(fresh, "a") {
		t.Fatal("disk write refused for the rebuilt release")
	}
	e.endCacheWrite(fresh, "a")
}

// TestHotHitTeachesFreshReleaseIndex checks that a rebuilt release learns
// exact segment ranges from shared RAM that outlived the parsed NZB.
func TestHotHitTeachesFreshReleaseIndex(t *testing.T) {
	f := newFakeFetcher()
	data := mkvBytes(43, 1_000_000)
	sizes := []int{100_000, 37_000, 150_000, 99_999, 1, 200_000, 50_000, 150_000, 100_000, 113_000}
	docA := post(t, f, 0, postFile{name: "lin.mkv", data: data, parts: sizes})
	docB := post(t, f, 1000, postFile{name: "other.mkv", data: mkvBytes(44, 5000)})
	memory := ramcache.New()
	defer memory.Close()
	memory.SetBudget(4 << 20)
	e := newTestEngine(t, f, nil, Options{MaxReleases: 1, MemoryCache: memory})
	srcA := openSource(t, e, "lin", docA)
	old := srcA.(*source).rel
	ctx := context.Background()
	for i := 1; i < len(sizes)-1; i++ {
		if _, err := e.segment(ctx, old, old.files[0], i, 0, fetchOpts{}); err != nil {
			t.Fatal(err)
		}
	}
	_ = srcA.Close()
	e.wg.Wait()
	_ = openSource(t, e, "other", docB) // trims the release state of A
	hits := e.Stats().HotHits
	src := openSource(t, e, "lin", docA)
	if src.(*source).rel == old {
		t.Fatal("release state was not rebuilt")
	}
	if e.Stats().HotHits <= hits {
		t.Fatal("rebuilt release did not read from shared RAM")
	}
	checkRandomReads(t, src, data, 9, 100)
}
