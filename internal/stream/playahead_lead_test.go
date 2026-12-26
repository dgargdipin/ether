package stream

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// roomCache reports a set admissible room.
type roomCache struct {
	memSegmentCache
	room atomic.Int64
}

func (c *roomCache) AdmissibleRoom() int64 { return c.room.Load() }

const goalDepth = 5 << 20 // the depth goalSource sets up

// goalSource opens a source with a playing reader at 2 MiB and a rate that
// makes the depth goalDepth, whose play-ahead loop has not started, so tests
// drive one plan at a time.
func goalSource(t *testing.T, f *fakeFetcher, e *Engine, name string) *source {
	t.Helper()
	doc := post(t, f, playPart, postFile{name: name, data: mkvBytes(41, playSize)})
	src := openSource(t, e, name, doc).(*source)
	playRead(t, src, 2<<20) // no rate yet: no loop starts
	src.playRate.Store(goalDepth / int64(e.playbackReadAhead().Seconds()))
	return src
}

func goalCursor(t *testing.T, src *source) *cursor {
	t.Helper()
	src.mu.Lock()
	defer src.mu.Unlock()
	if len(src.cursors) != 1 {
		t.Fatalf("%d readers, want 1", len(src.cursors))
	}
	return src.cursors[0]
}

func TestReadAheadLeadTarget(t *testing.T) {
	synctest.Test(t, testLeadTarget)
}
func testLeadTarget(t *testing.T) {
	f := newFakeFetcher()
	cache := &roomCache{}
	e := playEngine(t, f, cache)
	src := goalSource(t, f, e, "lead.mkv")
	c := goalCursor(t, src)
	today := c.next + src.playAheadBytes()
	if src.playAheadBytes() < goalDepth-1<<10 || today >= 16<<20 {
		t.Fatalf("depth %d from %d: the fixture needs room for a lead past it", src.playAheadBytes(), c.next)
	}
	other, _ := coveredSource(e)
	for _, tc := range []struct {
		name                    string
		lead, room, other, want int64
	}{
		{"no lead", 0, 64 << 20, -1, today},
		{"room unknown or none keeps the depth", 18 << 20, 0, -1, today},
		{"ample room reaches the lead", 18 << 20, 64 << 20, -1, c.next + 18<<20},
		{"short room bounds the extension", 18 << 20, 8 << 20, -1, today + 8<<20},
		{"room below the depth", 18 << 20, 1 << 20, -1, today + 1<<20},
		{"two viewers with leads split the room", 18 << 20, 16 << 20, 1, today + 8<<20},
		{"a viewer without a lead takes no share", 18 << 20, 16 << 20, 0, c.next + 18<<20},
		{"short lead keeps the depth", today - c.next - 1, 64 << 20, -1, today},
		{"lead equal to depth", today - c.next, 64 << 20, -1, today},
		{"a lead past the end of the file", 100 << 20, 1 << 30, -1, playSize},
	} {
		src.playLead.Store(nil)
		if tc.lead > 0 {
			src.playLead.Store(&readAheadLead{c.next, tc.lead})
		}
		cache.room.Store(tc.room)
		e.playSources.Delete(other)
		if tc.other >= 0 {
			other.playLead.Store(nil)
			if tc.other > 0 {
				other.playLead.Store(&readAheadLead{0, tc.other})
			}
			e.playSources.Store(other, struct{}{})
		}
		got, from, to, _ := src.playTarget()
		if got != c || to != tc.want {
			t.Errorf("%s: reader %p range [%d,%d), want %p ending at %d", tc.name, got, from, to, c, tc.want)
		}
	}
}

func TestReadAheadLeadReaderSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &stallFetcher{fakeFetcher: newFakeFetcher(), release: make(chan struct{})}
		cache := &roomCache{}
		cache.room.Store(10 << 20)
		src := goalSource(t, f.fakeFetcher, playEngine(t, f, cache), "start.mkv")
		c := goalCursor(t, src)
		synctest.Wait()
		src.playLead.Store(&readAheadLead{c.next, 20 << 20})
		c.consumed = 0
		if got, _, _, _ := src.playTarget(); got != c {
			t.Error("playhead reader did not start")
		}
		go src.playAheadBatch()
		synctest.Wait()
		if f.stalled.Load() == 0 {
			t.Fatal("no batch")
		}
		for _, off := range []int64{playSize - 1<<20, 10 << 20} {
			time.Sleep(time.Nanosecond)
			side := &cursor{next: off, used: time.Now(), consumed: 1024}
			src.mu.Lock()
			src.cursors = append(src.cursors, side)
			src.mu.Unlock()
			time.Sleep(playReplan)
			synctest.Wait()
			if got, _, _, _ := src.playTarget(); got != c || f.canceled.Load() != 0 {
				t.Error("short side read took fill")
			}
		}
		src.mu.Lock()
		seek := src.cursors[2]
		seek.consumed = playMinConsumed
		src.mu.Unlock()
		time.Sleep(playReplan)
		synctest.Wait()
		if got, _, _, _ := src.playTarget(); got != seek || f.canceled.Load() == 0 {
			t.Error("seek did not move fill")
		}
		src.plan.rarGap = true
		src.plan.lay = &layout{ext: []extent{{inner: 12 << 20, size: 1 << 20}, {}}}
		if _, _, end, _ := src.playTarget(); end != 12<<20 {
			t.Errorf("planned past gap: %d", end)
		}
	})
}

// 0 withdraws the lead; a source without a cache takes none.
func TestSetReadAheadLead(t *testing.T) {
	f := newFakeFetcher()
	e := playEngine(t, f, openCache(t, 1<<30))
	src := goalSource(t, f, e, "set.mkv")
	if !src.SetReadAheadLead(123, 9<<20) {
		t.Fatal("lead refused")
	}
	if got := src.playLead.Load(); got == nil || got.position != 123 || got.n != 9<<20 {
		t.Fatalf("lead %+v, want 9 MiB at 123", got)
	}
	if src.SetReadAheadLead(0, 0) || src.playLead.Load() != nil {
		t.Fatal("0 did not withdraw the lead")
	}
	if src.SetReadAheadLead(0, -1) || src.playLead.Load() != nil {
		t.Fatal("negative lead accepted")
	}

	bare := newTestEngine(t, f, nil, Options{PlaybackReadAhead: 5 * time.Minute})
	doc := post(t, f, playPart, postFile{name: "bare.mkv", data: mkvBytes(42, playSize)})
	if openSource(t, bare, "bare", doc).(*source).SetReadAheadLead(0, 10<<20) {
		t.Fatal("a source without a cache took the lead")
	}
}

func TestReadAheadLeadIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeFetcher()
		src := goalSource(t, f, playEngine(t, f, &roomCache{}), "idle.mkv")
		c := goalCursor(t, src)
		src.playLead.Store(&readAheadLead{n: 10 << 20})
		check := func(want bool) {
			t.Helper()
			if got, _, _, _ := src.playTarget(); (got != nil) != want {
				t.Fatalf("target %v, want %v", got != nil, want)
			}
		}
		check(true)
		time.Sleep(playIdle - time.Nanosecond)
		check(true)
		time.Sleep(time.Nanosecond)
		check(false)
		time.Sleep(time.Second)
		check(false)
		c.used = time.Now()
		check(true)
	})
}

// No articles are needed when stepping coverage through a large file.
func coveredSource(e *Engine) (*source, *cursor) {
	c := &cursor{next: 2 << 20, consumed: playMinConsumed, used: time.Now()}
	s := &source{e: e, plan: &plan{size: 32 << 30}, cursors: []*cursor{c}}
	s.lastRead.Store(c.used.UnixNano())
	s.playRate.Store(1 << 20)
	s.playLead.Store(&readAheadLead{n: 10 << 30})
	e.playSources.Store(s, struct{}{})
	c.playNext = c.next + s.playAheadBytes()
	return s, c
}

func TestReadAheadLeadTotalShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, order := range []string{"0000011111", "1111100000", "0101010101"} {
			cache := &roomCache{}
			cache.room.Store(16 << 20)
			e := playEngine(t, newFakeFetcher(), cache)
			a, ac := coveredSource(e)
			b, bc := coveredSource(e)
			base := ac.playNext
			for _, id := range order {
				s := []*source{a, b}[id-'0']
				c, from, to, _ := s.playTarget()
				if c == nil || max(from, to) != base+8<<20 {
					t.Fatalf("%s reader %c: target %d past depth, want 8 MiB", order, id, to-base)
				}
				n := min(max(0, to-from), 4<<20)
				c.playNext += n
				if cache.room.Add(-n) < 0 {
					t.Fatal("overspent room")
				}
			}
			if ac.playNext != base+8<<20 || bc.playNext != ac.playNext || cache.room.Load() != 0 {
				t.Fatal("unequal final coverage")
			}
		}
	})
}

func TestReadAheadLeadShareChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := &roomCache{}
		cache.room.Store(5_000_000_000)
		e := playEngine(t, newFakeFetcher(), cache)
		a, c := coveredSource(e)
		b, d := coveredSource(e)
		for range 3 {
			coveredSource(e)
		}
		base := c.playNext
		check := func(s *source, want int64) {
			t.Helper()
			got, _, to, _ := s.playTarget()
			if got == nil || to != base+want {
				t.Fatalf("end %d past depth, want %d", to-base, want)
			}
		}
		check(a, 1_000_000_000)
		// A had already filled 3 GB when four others joined.
		c.playNext += 3_000_000_000
		cache.room.Store(2_000_000_000)
		check(b, 500_000_000)
		if _, from, to, _ := a.playTarget(); to > from {
			t.Fatal("over share and still extending")
		}
		a.playPaused.Store(true)
		check(b, 500_000_000)
		a.playPaused.Store(false)
		c.playNext = base
		check(b, 400_000_000)
		a.playLead.Store(nil)
		check(b, 500_000_000)
		e.playSources.Delete(a)
		check(b, 500_000_000)
		d.playNext += 400_000_000
		cache.room.Store(1_600_000_000)
		d.next += 100_000_000
		check(b, 575_000_000)
		seek := &cursor{next: 12 << 30, consumed: playMinConsumed, used: d.used.Add(time.Second)}
		seek.playNext = seek.next + b.playAheadBytes()
		b.cursors = append(b.cursors, seek)
		check(b, 12<<30-(2<<20)+400_000_000)
		d.used = seek.used.Add(time.Second)
		check(b, 575_000_000)
	})
}

type fillingCache struct{ roomCache }

func (c *fillingCache) Put(id string, seg int, data []byte) error {
	c.room.Add(-playPart)
	return c.memSegmentCache.Put(id, seg, data)
}

type firstStall struct {
	*stallFetcher
	first string
}

func (f *firstStall) BodyPart(ctx context.Context, id string, groups []string, p core.Priority) ([]byte, core.ArticlePart, error) {
	if id == f.first {
		return f.stallFetcher.BodyPart(ctx, id, groups, p)
	}
	return f.fakeFetcher.BodyPart(ctx, id, groups, p)
}

// Delay the oldest article while the other slots finish. Even before
// coverage catches up, the rolling frontier must stay inside the share.
func TestReadAheadLeadDispatch(t *testing.T) {
	for _, mode := range []string{"batch", "rolling"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const name = "dispatch.mkv"
				f := &firstStall{&stallFetcher{fakeFetcher: newFakeFetcher(), release: make(chan struct{})}, postID(name, 6<<20/playPart+1)}
				cache := &fillingCache{}
				e := playEngine(t, f, cache)
				if mode == "rolling" {
					e = rollingEngine(t, f, cache)
				}
				e.UpdatePlaybackReadAhead(4 * time.Second)
				s := goalSource(t, f.fakeFetcher, e, name)
				synctest.Wait()
				c := goalCursor(t, s)
				c.consumed = playMinConsumed
				s.playRate.Store(1 << 20)
				c.playNext = c.next + s.playAheadBytes()
				s.playLead.Store(&readAheadLead{n: 20 << 20})
				e.playSources.Store(s, struct{}{})
				coveredSource(e)
				cache.room.Store(16 << 20)
				f.resetCounts()
				s.kickPlayAhead()
				synctest.Wait()
				if f.stalled.Load() != 1 {
					t.Fatal("oldest article did not stall")
				}
				for n := 10<<20/playPart + 1; n <= 14<<20/playPart; n++ {
					if got := f.calls(postID(name, n)); got != 1 {
						t.Fatalf("article %d fetched %d times", n, got)
					}
				}
				if f.calls(postID(name, 14<<20/playPart+1)) != 0 {
					t.Fatal("dispatched beyond 8 MiB")
				}
				close(f.release)
				synctest.Wait()
				if c.playNext != 14<<20 {
					t.Errorf("coverage %d, want 14 MiB", c.playNext)
				}
			})
		})
	}
}

func TestReadAheadLeadYieldsToDepth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := &roomCache{}
		cache.room.Store(16 << 20)
		e := playEngine(t, newFakeFetcher(), cache)
		a, c := coveredSource(e)
		b, d := coveredSource(e)
		base := c.playNext
		check := func(want int64) {
			t.Helper()
			_, _, end, _ := a.playTarget()
			if end != base+want {
				t.Errorf("extension %d, want %d", end-base, want)
			}
		}
		c.playNext += 4 << 20
		check(10 << 20)
		d.playNext = d.next
		check(0)
		b.playLead.Store(nil)
		check(0)
		c.playNext = c.next
		check(0)
		if got, _, to, _ := b.playTarget(); got == nil || to != base {
			t.Fatal("ordinary work blocked")
		}
		c.playNext = base
		for _, reason := range []string{"paused", "idle", "closed", "below low water", "gap", "caught up"} {
			b.playPaused.Store(reason == "paused")
			d.used = time.Now()
			b.closed = reason == "closed"
			d.playNext = d.next
			b.plan.rarGap = reason == "gap"
			switch reason {
			case "idle":
				d.used = d.used.Add(-playIdle)
			case "below low water":
				d.playNext = base - playLowWater + 1
			case "gap":
				b.plan.lay = &layout{ext: []extent{{inner: d.next, size: 1 << 20}, {}}}
			case "caught up":
				d.playNext = base
			}
			check(16 << 20)
		}
	})
}

func TestReadAheadWakesOrdinaryPeerAfterNearCreditExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := &roomCache{}
		cache.room.Store(16 << 20)
		e := playEngine(t, newFakeFetcher(), cache)
		lead, c := coveredSource(e)
		peer, d := coveredSource(e)
		peer.playLead.Store(nil)
		peer.playRate.Store(1024)
		d.window = peer.playAheadBytes()
		d.playNext = d.next
		peer.playWake = make(chan struct{}, 1)
		peer.playWaiting.Store(true)
		ordinary := c.playNext
		if w := peer.playWindow(); peer.playReady(w.from, w.ordinary, w.depth) {
			t.Fatal("fixture needs the peer to be covered by its near window")
		}
		if _, _, end, _ := lead.playTarget(); end <= ordinary {
			t.Fatal("covered peer prematurely blocked extension")
		}
		time.Sleep(activeStreamWindow + time.Nanosecond)
		if _, _, end, _ := lead.playTarget(); end != ordinary {
			t.Fatal("extension took priority over the peer's ordinary work")
		}
		select {
		case <-peer.playWake:
		default:
			t.Fatal("ordinary peer remained asleep after its near-window credit expired")
		}
		d.playNext = d.next + peer.playAheadBytes()
		if _, _, end, _ := lead.playTarget(); end <= ordinary {
			t.Fatal("extension stayed blocked after the peer recovered its ordinary depth")
		}
	})
}

func TestReadAheadLeadPublishesCursorOwnerBeforeWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeFetcher()
		s := goalSource(t, f, playEngine(t, f, &roomCache{}), "owner.mkv")
		synctest.Wait()
		s.mu.Lock()
		s.playRunning = true // let the test observe the first wake without dispatch
		s.mu.Unlock()
		s.playLead.Store(&readAheadLead{n: 10 << 20})
		for _, playID := range []string{"first", "second"} {
			time.Sleep(time.Nanosecond)
			tally := s.sessions.of(playID)
			cur, _ := s.readAheadPast(0, 4096, 0, tally)
			select {
			case <-s.playWake:
			default:
				t.Fatal("cursor did not wake the loop")
			}
			w := s.playWindow()
			if w.c != cur || w.owner != tally || s.playAheadFetchOpts(t.Context(), w.c, 1).tally != tally {
				t.Fatalf("eligible cursor lacks the tally for %q at its first wake", playID)
			}
		}
		s.readAheadPast(0, 2048, 0, s.sessions.of("trailing"))
		if w := s.playWindow(); w.owner == nil || w.owner.playID != "second" {
			t.Fatal("a short read behind the cursor claimed its future bytes")
		}
	})
}

func TestReadAheadLeadResumesAfterPeerFill(t *testing.T) {
	for _, mode := range []string{"batch", "rolling"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeFetcher()
				cache := &roomCache{}
				cache.room.Store(16 << 20)
				e := playEngine(t, f, cache)
				if mode == "rolling" {
					e = rollingEngine(t, f, cache)
				}
				a := goalSource(t, f, e, "resume.mkv")
				synctest.Wait()
				c := goalCursor(t, a)
				c.playNext = c.next + a.playAheadBytes()
				base := c.playNext
				a.playLead.Store(&readAheadLead{n: 14 << 20})
				b, d := coveredSource(e)
				b.playLead.Store(nil)
				d.playNext = 0
				a.kickPlayAhead()
				synctest.Wait()
				a.mu.Lock()
				if c.playNext != base {
					t.Errorf("extended before peer fill: %d", c.playNext)
				}
				a.mu.Unlock()
				b.mu.Lock()
				d.playNext = d.next + b.playAheadBytes()
				b.mu.Unlock()
				time.Sleep(playReplan)
				synctest.Wait()
				if c.playNext != c.next+14<<20 {
					t.Fatal("did not resume")
				}
			})
		})
	}
}

// Only the nearest active cursor at or just ahead of the playhead may
// start before it has consumed the ordinary minimum.
func TestReadAheadLeadPlayhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := playEngine(t, newFakeFetcher(), &roomCache{})
		const mib = 1 << 20
		const seek = 40 * mib
		const lead = 60 * mib
		now := time.Now()
		open := &cursor{next: playPart, used: now}
		player := &cursor{next: seek, used: now}
		newer := func(off int64) *cursor { return &cursor{next: off, used: now.Add(time.Nanosecond), consumed: 1024} }
		index, subtitle, near := newer(127*mib), newer(90*mib), newer(seek+2*mib)
		normal := newer(80 * mib)
		normal.consumed = playMinConsumed
		idle := &cursor{next: seek, used: now.Add(-playIdle)}
		viewer := &sessionTally{playID: "viewer"}
		for _, c := range []*cursor{open, player, index, subtitle, near, normal, idle} {
			c.tally.Store(viewer)
		}
		for _, tc := range []struct {
			name                string
			position, n         int64
			first, second, want *cursor
		}{
			{"open", 0, lead, open, nil, open},
			{"seek", seek, lead, player, nil, player},
			{"index at end", seek, lead, player, index, player},
			{"subtitle scan", seek, lead, player, subtitle, player},
			{"two short readers", seek, lead, player, near, player},
			{"closest listed last", seek, lead, near, player, player},
			{"report moves to second reader", near.next, lead, player, near, near},
			{"negative report", -1, lead, open, nil, nil},
			{"reader behind report", seek + 1, lead, player, nil, nil},
			{"15 seconds ahead", seek - 15*mib, lead, player, nil, player},
			{"too far ahead", seek - 15*mib - 1, lead, player, nil, nil},
			{"idle closest", seek, lead, idle, near, near},
			{"ordinary reader still eligible", seek, lead, player, normal, normal},
			{"no lead on open", 0, 0, open, nil, nil},
			{"no lead on seek", seek, 0, player, near, nil},
			{"no lead after consumption", seek, 0, player, normal, normal},
		} {
			s := &source{e: e, plan: &plan{size: 128 * mib}, cursors: []*cursor{tc.first}}
			if tc.second != nil {
				s.cursors = append(s.cursors, tc.second)
			}
			// An idle loop needs a wake even for the same length
			// when a seek changes the reported position.
			s.SetReadAheadLead(100*mib, lead)
			s.ctx, s.playRunning, s.playWake = t.Context(), true, make(chan struct{}, 1)
			s.playRate.Store(mib)
			s.SetReadAheadLead(tc.position, tc.n)
			if tc.n > 0 && len(s.playWake) == 0 {
				t.Errorf("%s: position change did not wake fill", tc.name)
			}
			if got := s.DrivingReadAhead(viewer.playID, tc.position, tc.n); got != (tc.want != nil && tc.n > 0) {
				t.Errorf("%s: driving = %t", tc.name, got)
			}
			if got, _, _, _ := s.playTarget(); got != tc.want {
				t.Errorf("%s: selected %p, want %p", tc.name, got, tc.want)
			}
		}
	})
}

type cappedPlayCache struct {
	roomCache
	limit int64
}

func (c *cappedPlayCache) PlaybackUsageLimit() int64 { return c.limit }
func (*cappedPlayCache) UsageLimit() int64           { panic("read-ahead waited for the cache limit") }

func TestReadAheadLeadDriving(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := &cappedPlayCache{}
		e := playEngine(t, newFakeFetcher(), cache)
		s, c := coveredSource(e)
		for _, tc := range []struct {
			name  string
			limit int64
			want  bool
		}{
			{"zero measured cap", 0, false},
			{"cap too small for ordinary depth", 3, false},
			{"zero extension room", 1 << 30, true},
			{"unlimited", -1, true},
		} {
			cache.limit = tc.limit
			got := s.DrivingReadAhead("", c.next, 10<<30)
			planned := s.playWindow().c == c
			if got != tc.want || planned != tc.want {
				t.Errorf("%s: driving %t, planner %t, want %t", tc.name, got, planned, tc.want)
			}
		}
	})
}

// A later report can change the shared lead. Each reserve must compare
// the selected reader with its own playhead and lead.
func TestReadAheadLeadDrivingForReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, c := coveredSource(playEngine(t, newFakeFetcher(), &roomCache{}))
		const mib = 1 << 20
		const lead = 60 * mib
		c.next = 100 * mib
		c.tally.Store(&sessionTally{playID: "viewer"})
		s.playLead.Store(&readAheadLead{position: c.next, n: mib})
		for _, tc := range []struct {
			name        string
			position, n int64
			want        bool
		}{
			{"at playhead", c.next, lead, true},
			{"behind", c.next + 1, lead, false},
			{"trailing viewer", 0, lead, false},
			{"within lead", 40 * mib, lead, true},
			{"including player buffer", 25 * mib, lead, true},
			{"one byte past buffer", 25*mib - 1, lead, false},
			{"no lead", c.next, 0, false},
			{"large lead", 1, 1<<63 - 1, true},
		} {
			if got := s.DrivingReadAhead("viewer", tc.position, tc.n); got != tc.want {
				t.Errorf("%s: driving %t, want %t", tc.name, got, tc.want)
			}
		}
	})
}

func TestReadAheadLeadForeignReadNeedsIndexedCoverage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const name = "partial.mkv"
		const end = 2 * playPart
		const lead = 4 * playPart
		f := newFakeFetcher()
		doc := post(t, f, playPart, postFile{name: name, data: mkvBytes(41, 8*playPart)})
		cache := openCache(t, 16<<20)
		e := newTestEngine(t, f, cache, Options{PlaybackReadAhead: time.Minute, ReadParallel: 1})
		s := openSource(t, e, name, doc).(*source)
		f.setMissing(postID(name, 2))
		ctx := core.WithPlaybackRead(t.Context(), core.PlaybackRead{PlayID: "foreign"})
		if n, err := s.ReadAtContext(ctx, make([]byte, end), 0); n != playPart || err == nil {
			t.Fatalf("foreign read = %d, %v, want one delivered part and an error", n, err)
		}
		synctest.Wait()
		if !onDisk(s, cache, 0, playPart) || onDisk(s, cache, playPart, playPart) {
			t.Fatal("fixture needs a cached first part and a hole before the cursor")
		}
		s.playRate.Store(playPart / 60)
		s.playLead.Store(&readAheadLead{n: lead})
		if w := s.playWindow(); w.offset != end || w.owner == nil || w.owner.playID != "foreign" {
			t.Fatalf("planner did not select the foreign cursor at %d: %+v", end, w)
		}
		if s.DrivingReadAhead("follower", 0, lead) {
			t.Fatal("foreign read displaced the follower reserve across an uncached hole")
		}
	})
}
