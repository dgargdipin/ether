package stream

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type slotsFetcher struct {
	*allowanceFetcher
	slots atomic.Int32
}

func (f *slotsFetcher) ReadAheadSlots() int { return int(f.slots.Load()) }

func setCursors(s *source, consumed ...int64) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cursors = nil
	for i, c := range consumed {
		// Later entries were used more recently (a seek adds the newest);
		// all but the newest have gone idle.
		used := now.Add(-cursorActiveWindow - time.Duration(len(consumed)-i)*time.Millisecond)
		if i == len(consumed)-1 {
			used = now
		}
		s.cursors = append(s.cursors, &cursor{next: int64(i) << 20, consumed: c, delivered: c, used: used})
	}
	s.lastRead.Store(now.UnixNano())
}

func gateFixture(t *testing.T, readAhead int, sources int) (*slotsFetcher, []*source) {
	f := &slotsFetcher{allowanceFetcher: &allowanceFetcher{fakeFetcher: newFakeFetcher()}}
	f.allowance.Store(7) // 8 connections minus the live slot
	f.slots.Store(14)    // the provider's round trip passed the pipelining gate
	e := newTestEngine(t, f, nil, Options{ReadAheadParallel: readAhead, PrefetchParallel: 2})
	var out []*source
	for i := range sources {
		doc := post(t, f.fakeFetcher, 256<<10, postFile{name: "a.mkv", data: mkvBytes(uint64(80+i), 1<<20)})
		out = append(out, openSource(t, e, string(rune('a'+i)), doc).(*source))
	}
	return f, out
}

// An established sequential reader that fills its connection share may queue
// up to the provider's pipeline slots; a fresh cursor, a seek, a reader that
// does not need its full share and a provider that fails the gate stay at one
// fetch per connection.
func TestGatedReadAheadDepth(t *testing.T) {
	f, srcs := gateFixture(t, 16, 1)
	s := srcs[0]

	setCursors(s, playMinConsumed)
	if got := s.raQueueLimit(); got != 14 {
		t.Fatalf("established reader: %d read-ahead fetches, want 14", got)
	}
	setCursors(s, 1<<20)
	if got := s.raQueueLimit(); got != 7 {
		t.Fatalf("fresh reader: %d, want 7", got)
	}
	// A seek: the old position is established, the newest is not.
	setCursors(s, playMinConsumed, 64<<10)
	if got := s.raQueueLimit(); got != 7 {
		t.Fatalf("after a seek: %d, want 7", got)
	}
	setCursors(s, playMinConsumed, 64<<10, playMinConsumed)
	if got := s.raQueueLimit(); got != 14 {
		t.Fatalf("new position established: %d, want 14", got)
	}
	f.slots.Store(7) // samples unknown or below the threshold
	if got := s.raQueueLimit(); got != 7 {
		t.Fatalf("gate closed: %d, want 7", got)
	}
}

func TestGatedReadAheadOnlyWhenShareIsFull(t *testing.T) {
	_, srcs := gateFixture(t, 4, 1)
	setCursors(srcs[0], playMinConsumed)
	if got := srcs[0].raQueueLimit(); got != 4 {
		t.Fatalf("reader wanting 4 of 7 connections: %d, want 4", got)
	}
}

// With another stream active no reader queues beyond its connection share:
// free workers could otherwise carry its extra fetches onto the sockets of
// the other stream's share. Alone again, the extra depth returns.
func TestGatedReadAheadCompetingStreams(t *testing.T) {
	f, srcs := gateFixture(t, 16, 2)
	a, b := srcs[0], srcs[1]
	for _, tc := range []struct{ allowance, slots, share int32 }{{7, 14, 3}, {4, 8, 2}} {
		f.allowance.Store(tc.allowance) // 8 and 5 connections
		f.slots.Store(tc.slots)
		setCursors(a, playMinConsumed)
		setCursors(b, playMinConsumed)
		if ga, gb := a.raQueueLimit(), b.raQueueLimit(); ga != int(tc.share) || gb != int(tc.share) {
			t.Fatalf("allowance %d, two established streams: %d and %d, want %d each", tc.allowance, ga, gb, tc.share)
		}
		setCursors(b, 64<<10)
		if ga := a.raQueueLimit(); ga != int(tc.share) {
			t.Fatalf("allowance %d, established beside a fresh stream: %d, want %d", tc.allowance, ga, tc.share)
		}
	}
	b.lastRead.Store(time.Now().Add(-2 * activeStreamWindow).UnixNano())
	setCursors(a, playMinConsumed)
	if ga := a.raQueueLimit(); ga != 8 {
		t.Fatalf("alone again: %d, want 8", ga)
	}

	t.Run("shared hot buffer", func(t *testing.T) {
		const (
			part         = 256 << 10
			hot          = 16 << 20
			participants = 4
			share        = hot / 2 / participants
		)
		f := &slotsFetcher{allowanceFetcher: &allowanceFetcher{fakeFetcher: newFakeFetcher()}}
		f.allowance.Store(16)
		f.slots.Store(32)
		e := newTestEngine(t, f, nil, Options{HotBufferBytes: hot, ReadAheadParallel: 16})
		var sources []*source
		for i := range participants {
			name := string(rune('a'+i)) + ".mkv"
			doc := post(t, f.fakeFetcher, part, postFile{name: name, data: mkvBytes(uint64(100+i), 12<<20)})
			src := openSource(t, e, name, doc).(*source)
			src.SetPlaybackRate(16 << 20)
			setCursors(src, 0) // all four readers have arrived before any fill
			sources = append(sources, src)
		}
		for _, src := range sources {
			src.readAhead(0, part)
		}
		for _, src := range sources {
			src.raWG.Wait()
		}
		for _, src := range sources {
			src.mu.Lock()
			frontier := src.cursors[0].frontier
			src.mu.Unlock()
			if frontier != part+share {
				t.Fatalf("%s prefetched through %d, want %d", src.releaseID, frontier, part+share)
			}
			for i := 1; i <= share/part; i++ {
				if !e.hot.has(segKey{src.rel.digest, src.plan.vols[0].cacheSlot(i)}) {
					t.Fatalf("%s lost prefetched article %d to competing read-ahead", src.releaseID, i+1)
				}
			}
		}
		for _, src := range sources[1:] {
			if err := src.Close(); err != nil {
				t.Fatal(err)
			}
		}
		alone := sources[0]
		alone.kickReadAhead()
		alone.raWG.Wait()
		alone.mu.Lock()
		frontier := alone.cursors[0].frontier
		alone.mu.Unlock()
		if frontier != part+hot/2 {
			t.Fatalf("lone reader prefetched through %d, want %d", frontier, part+hot/2)
		}
	})
}

// Without slot reporting the budget is the connection share, as before.
func TestReadAheadWithoutSlotsReport(t *testing.T) {
	f := &allowanceFetcher{fakeFetcher: newFakeFetcher()}
	f.allowance.Store(7)
	e := newTestEngine(t, f, nil, Options{ReadAheadParallel: 16})
	doc := post(t, f.fakeFetcher, 256<<10, postFile{name: "a.mkv", data: mkvBytes(90, 1<<20)})
	s := openSource(t, e, "a", doc).(*source)
	setCursors(s, playMinConsumed)
	if got := s.raQueueLimit(); got != 7 {
		t.Fatalf("%d read-ahead fetches, want 7", got)
	}
}

// A fresh cursor qualifies only on delivered bytes: one large read at a seek
// that has not completed does not open the extra depth.
func TestGatedReadAheadCountsDeliveredBytes(t *testing.T) {
	_, srcs := gateFixture(t, 16, 1)
	s := srcs[0]
	s.mu.Lock()
	s.cursors = []*cursor{{next: playMinConsumed, consumed: playMinConsumed, used: time.Now()}}
	s.mu.Unlock()
	s.lastRead.Store(time.Now().UnixNano())
	if got := s.raQueueLimit(); got != 7 {
		t.Fatalf("requested but undelivered: %d, want 7", got)
	}
}

// With the gate closed the budget is the connection share exactly, and
// asking for it allocates nothing more than asking for the share.
func TestGateClosedKeepsShareAtNoCost(t *testing.T) {
	f, srcs := gateFixture(t, 16, 1)
	s := srcs[0]
	f.slots.Store(7)
	setCursors(s, playMinConsumed)
	if q, l := s.raQueueLimit(), s.raLimit(); q != l {
		t.Fatalf("gate closed: queue limit %d, share limit %d", q, l)
	}
	share := testing.AllocsPerRun(100, func() { s.raLimit() })
	queued := testing.AllocsPerRun(100, func() { s.raQueueLimit() })
	if queued != share {
		t.Fatalf("allocations: %v with the gate check, %v without", queued, share)
	}
	// Non-sequential reads (each a fresh cursor) and a second reader also
	// keep one fetch per connection with the gate open.
	f.slots.Store(14)
	setCursors(s, 64<<10, 64<<10, 64<<10)
	if q, l := s.raQueueLimit(), s.raLimit(); q != l {
		t.Fatalf("non-sequential reader: queue limit %d, share limit %d", q, l)
	}
}

// Two readers on one source, each with its own active cursor, keep one fetch
// per connection even when the established one read last.
func TestTwoActiveCursorsKeepShare(t *testing.T) {
	_, srcs := gateFixture(t, 16, 1)
	s := srcs[0]
	now := time.Now()
	s.mu.Lock()
	s.cursors = []*cursor{
		{next: 64 << 20, consumed: 1 << 20, delivered: 1 << 20, used: now.Add(-time.Millisecond)},
		{next: 1 << 20, consumed: playMinConsumed, delivered: playMinConsumed, used: now},
	}
	s.mu.Unlock()
	s.lastRead.Store(now.UnixNano())
	if got := s.raQueueLimit(); got != 7 {
		t.Fatalf("two active cursors: %d read-ahead fetches, want 7", got)
	}
}

// While a source queues past its connection share every read-ahead fetch it
// takes is marked raised for the fetcher; with the gate closed none is.
func TestRaisedSlotsMarked(t *testing.T) {
	f, srcs := gateFixture(t, 16, 1)
	s := srcs[0]
	for _, slots := range []int32{14, 7} {
		f.slots.Store(slots)
		setCursors(s, playMinConsumed)
		var rels []func()
		var raised int
		for range slots {
			rel, r, err := s.meter.acquireRaised(context.Background(), core.PriorityReadahead)
			if err != nil {
				t.Fatal(err)
			}
			rels = append(rels, rel)
			if r {
				raised++
			}
		}
		for _, r := range rels {
			r()
		}
		if want := map[int32]int{14: 14, 7: 0}[slots]; raised != want {
			t.Fatalf("slots %d: %d raised, want %d", slots, raised, want)
		}
	}
}

func TestForwardJumpPausesRaisedReadAhead(t *testing.T) {
	_, srcs := gateFixture(t, 16, 1)
	s := srcs[0]
	setCursors(s, playMinConsumed)
	c := s.cursors[0]
	c.window = s.plan.size
	c.frontier = s.plan.size // keep this test on cursor state, without network work
	jump := s.plan.size / 2
	cursor, afterJump := s.readAheadPast(jump, 1, 0, nil)
	if cursor != c || !afterJump {
		t.Fatal("the short jump must stay on the existing cursor and mark demand")
	}
	if got := s.raQueueLimit(); got != 7 {
		t.Fatalf("after a short jump: %d read-ahead slots, want 7", got)
	}
	s.mu.Lock()
	c.delivered = c.raisedAfter
	s.mu.Unlock()
	if got := s.raQueueLimit(); got != 14 {
		t.Fatalf("after sequential delivery resumes: %d read-ahead slots, want 14", got)
	}
}
