package stream

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
)

// stallFetcher is a slow provider for background work: every
// PriorityPrefetch article waits for release (or cancellation), while demand
// and near read-ahead articles are served at once.
type stallFetcher struct {
	*fakeFetcher
	release  chan struct{}
	stalled  atomic.Int64 // prefetch articles waiting now
	canceled atomic.Int64 // prefetch articles abandoned by cancellation
}

func (f *stallFetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	if prio == core.PriorityPrefetch {
		f.stalled.Add(1)
		select {
		case <-f.release:
			f.stalled.Add(-1)
		case <-ctx.Done():
			f.stalled.Add(-1)
			f.canceled.Add(1)
			return nil, core.ArticlePart{}, ctx.Err()
		}
	}
	return f.fakeFetcher.BodyPart(ctx, id, groups, prio)
}

const (
	playPart = 256 << 10
	playSize = 24 << 20
	// 24 MiB over 24 minutes: one MiB per minute of media.
	playDuration = 24 * time.Minute
)

func playEngine(t *testing.T, f core.ArticleFetcher, cache core.SegmentCache) *Engine {
	t.Helper()
	return newTestEngine(t, f, cache, Options{
		HotBufferBytes: 8 << 20, ReadAheadMin: 1 << 20, ReadAheadMax: 1 << 20,
		PlaybackReadAhead: 5 * time.Minute,
	})
}

func openCache(t *testing.T, budget int64) *segcache.Cache {
	t.Helper()
	c, err := segcache.Open(t.TempDir(), budget, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// playRead reads [0, n) sequentially like a player.
func playRead(t *testing.T, src *source, n int64) {
	t.Helper()
	buf := make([]byte, playPart)
	for off := int64(0); off < n; off += int64(len(buf)) {
		if _, err := src.ReadAt(buf, off); err != nil {
			t.Fatalf("read at %d: %v", off, err)
		}
	}
}

// onDisk reports whether every segment of [off, off+n) is in the cache.
func onDisk(src *source, c *segcache.Cache, off, n int64) bool {
	for _, pc := range src.plan.fetchPieces(off, n) {
		pf := src.plan.vols[pc.vol]
		for _, i := range pf.slotsFor(pc.off, pc.n) {
			if !c.Has(src.releaseID, pf.segBase+i) {
				return false
			}
		}
	}
	return true
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	// Generous: CI runners (macOS, -race) are many times slower than a
	// workstation; the condition returns as soon as it holds.
	deadline := time.Now().Add(60 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// playCovered is what the loop guarantees on disk ahead of a reader that
// stopped at next. It replans only once the target has moved a low-water mark
// past what it covered, so a reader that stops leaves coverage anywhere in
// (target-lowWater, target], depending on where the reader was when the last
// batch was planned: one planned at 2.75 MiB, with the reader then stopping at
// 3 MiB, leaves the target 256 KiB short, under the mark, for good.
func playCovered(src *source, next int64) int64 {
	depth := src.playAheadBytes()
	return next + depth - min(int64(playLowWater), depth/8)
}

func TestPlaybackReadAheadKeepsMinutesOnDisk(t *testing.T) {
	f := newFakeFetcher()
	f.latency = 3 * time.Millisecond // a slow provider
	doc := post(t, f, playPart, postFile{name: "play.mkv", data: mkvBytes(31, playSize)})
	cache := openCache(t, 1<<30)
	e := playEngine(t, f, cache)
	src := openSource(t, e, "play", doc).(*source)

	// Without a running time (prewarm, detail pages) nothing is read ahead.
	playRead(t, src, 2<<20)
	time.Sleep(50 * time.Millisecond)
	if n := f.prio(core.PriorityPrefetch); n != 0 {
		t.Fatalf("read ahead %d articles before playback reported a duration", n)
	}

	src.SetPlaybackDuration(playDuration)
	playRead(t, src, 3<<20) // three minutes in
	// Five minutes ahead of the reader (less the low-water mark), past the
	// 1 MiB in-memory window.
	covered := playCovered(src, 3<<20)
	if covered <= 7<<20 {
		t.Fatalf("covered target %d is not minutes past the in-memory window", covered)
	}
	waitFor(t, "five minutes ahead on disk", func() bool { return onDisk(src, cache, 4<<20, covered-4<<20) })
	if f.prio(core.PriorityPrefetch) == 0 {
		t.Fatal("playback read-ahead did not use the background lane")
	}
	time.Sleep(100 * time.Millisecond)
	// Bounded: nothing past five minutes (plus the part straddling it).
	for n := (8<<20)/playPart + 2; n <= playSize/playPart; n++ {
		if c := f.calls(postID("play.mkv", n)); c != 0 {
			t.Fatalf("part %d (past the target) fetched %d times", n, c)
		}
	}

	// The target follows the reader.
	playRead(t, src, 6<<20)
	covered = playCovered(src, 6<<20)
	if covered <= 8<<20 {
		t.Fatalf("covered target %d does not pass the previous target", covered)
	}
	waitFor(t, "target to follow the reader", func() bool { return onDisk(src, cache, 8<<20, covered-8<<20) })
}

func TestPlaybackReadAheadNeverDelaysDemandReads(t *testing.T) {
	f := &stallFetcher{fakeFetcher: newFakeFetcher(), release: make(chan struct{})}
	defer close(f.release)
	doc := post(t, f.fakeFetcher, playPart, postFile{name: "demand.mkv", data: mkvBytes(32, playSize)})
	e := playEngine(t, f, openCache(t, 1<<30))
	src := openSource(t, e, "demand", doc).(*source)
	src.SetPlaybackDuration(playDuration)
	playRead(t, src, 1<<20)
	waitFor(t, "read-ahead stalled on the provider", func() bool { return f.stalled.Load() > 0 })

	buf := make([]byte, playPart)
	// Continuing playback into bytes the stalled read-ahead is fetching,
	// and seeking far away, are both served at once.
	for _, off := range []int64{1 << 20, 3 << 20, 20 << 20} {
		if _, err := src.ReadAt(buf, off); err != nil {
			t.Fatalf("read at %d: %v", off, err)
		}
	}
	if f.stalled.Load() == 0 {
		t.Fatal("the stall ended early; the test proved nothing")
	}
}

func TestPlaybackReadAheadStopsOnClose(t *testing.T) {
	f := &stallFetcher{fakeFetcher: newFakeFetcher(), release: make(chan struct{})}
	defer close(f.release)
	doc := post(t, f.fakeFetcher, playPart, postFile{name: "close.mkv", data: mkvBytes(33, playSize)})
	e := playEngine(t, f, openCache(t, 1<<30))
	src := openSource(t, e, "close", doc).(*source)
	src.SetPlaybackDuration(playDuration)
	playRead(t, src, 1<<20)
	waitFor(t, "read-ahead running", func() bool { return f.stalled.Load() > 0 })

	done := make(chan struct{})
	go func() { _ = src.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited for stalled read-ahead")
	}
	waitFor(t, "stalled fetches cancelled", func() bool { return f.stalled.Load() == 0 })
	if f.canceled.Load() == 0 {
		t.Fatal("stalled read-ahead was not cancelled")
	}
	before := f.prio(core.PriorityPrefetch)
	src.kickPlayAhead()
	time.Sleep(50 * time.Millisecond)
	if after := f.prio(core.PriorityPrefetch); after != before {
		t.Fatalf("read-ahead fetched %d articles after Close", after-before)
	}
	running := 0
	e.playSources.Range(func(any, any) bool { running++; return true })
	if running != 0 {
		t.Fatalf("%d read-ahead loops still running", running)
	}
}

func TestPlaybackReadAheadRespectsCacheLimit(t *testing.T) {
	f := newFakeFetcher()
	doc := post(t, f, playPart, postFile{name: "budget.mkv", data: mkvBytes(34, playSize)})
	// A 8 MiB budget leaves 2 MiB for read-ahead, not the 5 MiB asked for.
	cache := openCache(t, 8<<20)
	e := playEngine(t, f, cache)
	src := openSource(t, e, "budget", doc).(*source)
	src.SetPlaybackDuration(playDuration)
	if got := src.playAheadBytes(); got != 2<<20 {
		t.Fatalf("read-ahead depth = %d, want the 2 MiB cache share", got)
	}
	playRead(t, src, 2<<20)
	waitFor(t, "budgeted read-ahead", func() bool {
		src.mu.Lock()
		defer src.mu.Unlock()
		return len(src.cursors) > 0 && src.cursors[0].playNext >= 4<<20
	})
	if got := src.BufferedAhead(); got < 2<<20 {
		t.Fatalf("buffered ahead = %d, want at least the 2 MiB read-ahead", got)
	}
	time.Sleep(100 * time.Millisecond)
	for n := (4<<20)/playPart + 2; n <= playSize/playPart; n++ {
		if c := f.calls(postID("budget.mkv", n)); c != 0 {
			t.Fatalf("part %d (past the cache share) fetched %d times", n, c)
		}
	}

	// Free space below the floor's margin shrinks it further.
	cache.SetDiskUsage(func() (int64, int64, error) {
		const total = 100 << 30
		return total, segcache.MinFreeBytes(total) + 4<<20, nil
	})
	if got, limit := src.playAheadBytes(), cache.UsageLimit(); limit > 8<<20 || got != limit/4 {
		t.Fatalf("read-ahead depth = %d with cache limit %d", got, limit)
	}
	// A cache that retains nothing turns it off; so does the owner setting.
	cache.SetPolicy(segcache.Policy{Mode: "off"})
	if got := src.playAheadBytes(); got != 0 {
		t.Fatalf("read-ahead depth = %d with media caching off", got)
	}
	cache.SetPolicy(segcache.Policy{})
	e.UpdatePlaybackReadAhead(0)
	if got := src.playAheadBytes(); got != 0 {
		t.Fatalf("read-ahead depth = %d when turned off", got)
	}
}

// A paused viewer's source keeps its loop until the session closes, but it
// must not shrink the read-ahead of viewers still playing (Codex review on
// #274): only sources read within playIdle share the cache allowance.
func TestPausedSourceDoesNotShrinkOthersReadAhead(t *testing.T) {
	f := newFakeFetcher()
	docA := post(t, f, playPart, postFile{name: "a.mkv", data: mkvBytes(35, playSize)})
	docB := post(t, f, playPart, postFile{name: "b.mkv", data: mkvBytes(36, playSize)})
	cache := openCache(t, 8<<20) // 2 MiB of read-ahead for one viewer
	e := playEngine(t, f, cache)
	a := openSource(t, e, "a", docA).(*source)
	b := openSource(t, e, "b", docB).(*source)
	for _, src := range []*source{a, b} {
		src.SetPlaybackDuration(playDuration)
		playRead(t, src, 1<<20)
	}
	waitFor(t, "both read-ahead loops", func() bool {
		n := 0
		e.playSources.Range(func(any, any) bool { n++; return true })
		return n == 2
	})
	if got := a.playAheadBytes(); got != 1<<20 {
		t.Fatalf("two playing viewers: depth %d, want half the 2 MiB share", got)
	}
	b.lastRead.Store(time.Now().Add(-2 * playIdle).UnixNano()) // paused
	if got := a.playAheadBytes(); got != 2<<20 {
		t.Fatalf("other viewer paused: depth %d, want the whole 2 MiB share", got)
	}
	playRead(t, b, 1<<20) // resumed
	if got := a.playAheadBytes(); got != 1<<20 {
		t.Fatalf("other viewer resumed: depth %d, want half again", got)
	}
}

// slowArticleFetcher holds the first background (PriorityPrefetch) request
// for article id until release or cancellation; every other article is
// served at once.
type slowArticleFetcher struct {
	*fakeFetcher
	id       string
	release  chan struct{}
	taken    atomic.Bool
	stalled  atomic.Bool
	canceled atomic.Bool
}

func (f *slowArticleFetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	if prio == core.PriorityPrefetch && id == f.id && f.taken.CompareAndSwap(false, true) {
		f.stalled.Store(true)
		select {
		case <-f.release:
		case <-ctx.Done():
			f.canceled.Store(true)
			f.stalled.Store(false)
			return nil, core.ArticlePart{}, ctx.Err()
		}
		f.stalled.Store(false)
	}
	return f.fakeFetcher.BodyPart(ctx, id, groups, prio)
}

// One slow article holds only its own chunk: the other read-ahead slots keep
// fetching well past where a fixed 64 MiB batch would have waited for it, and
// coverage (BufferedAhead) stops in front of the slow article until it lands.
func TestPlaybackReadAheadSlowArticleDoesNotStallTheWindow(t *testing.T) {
	const (
		part = 1 << 20
		size = 160 << 20
	)
	// The reader stops at 2 MiB with a 1 MiB in-memory window, so the buffer
	// fill starts at 3 MiB: its first chunk begins with part 4, the slow one.
	// (Stalling whichever background article comes first would depend on which
	// of the parallel chunks reaches the provider first.)
	f := &slowArticleFetcher{fakeFetcher: newFakeFetcher(), id: postID("window.mkv", 4), release: make(chan struct{})}
	released := false
	defer func() {
		if !released {
			close(f.release)
		}
	}()
	doc := post(t, f.fakeFetcher, part, postFile{name: "window.mkv", data: mkvBytes(33, size)})
	cache := openCache(t, 4<<30)
	e := newTestEngine(t, f, cache, Options{
		HotBufferBytes: 8 << 20, ReadAheadMin: 1 << 20, ReadAheadMax: 1 << 20,
		// 1 MiB per minute of media: 120 minutes ahead is 120 MiB.
		PlaybackReadAhead: 120 * time.Minute,
		// Raised parallelism: the rolling window.
		ReadAheadParallel: 16, PrefetchParallel: 8,
	})
	src := openSource(t, e, "window", doc).(*source)
	src.SetPlaybackDuration(160 * time.Minute)
	playRead(t, src, 2<<20)
	waitFor(t, "the slow article to stall", f.stalled.Load)

	// The window moves on: data from 80 MiB on (beyond any 64 MiB batch that
	// starts after the reader) reaches the disk while the article still waits.
	waitFor(t, "the window to pass the slow article", func() bool { return onDisk(src, cache, 80<<20, 16<<20) })
	if !f.stalled.Load() {
		t.Fatal("the slow article finished early; the test proved nothing")
	}
	if got := src.BufferedAhead(); got > 4<<20 {
		t.Fatalf("coverage %d MiB passed the slow article", got>>20)
	}

	close(f.release)
	released = true
	waitFor(t, "coverage to pass the slow article once it lands", func() bool { return src.BufferedAhead() >= 96<<20 })
}

// staleRegionFetcher holds every background (PriorityPrefetch) article in
// stall until its fetch is canceled; every other article is served at once.
type staleRegionFetcher struct {
	*fakeFetcher
	stall    map[string]bool
	stalled  atomic.Int64 // background articles waiting now
	canceled atomic.Int64 // background articles abandoned by cancellation
}

func (f *staleRegionFetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	if prio == core.PriorityPrefetch && f.stall[id] {
		f.stalled.Add(1)
		<-ctx.Done()
		f.stalled.Add(-1)
		f.canceled.Add(1)
		return nil, core.ArticlePart{}, ctx.Err()
	}
	return f.fakeFetcher.BodyPart(ctx, id, groups, prio)
}

// After a seek the buffer fill moves to the new position without waiting for
// the chunks still in flight ahead of the old one: they are canceled, and the
// new position is filled while the old position's articles would still hang.
func TestPlaybackReadAheadSeekCancelsChunksOfTheOldPosition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			part = 1 << 20
			size = 160 << 20
			seek = 100 << 20
		)
		f := &staleRegionFetcher{fakeFetcher: newFakeFetcher(), stall: map[string]bool{}}
		for n := 1; n <= seek/part; n++ {
			f.stall[postID("seek.mkv", n)] = true
		}
		doc := post(t, f.fakeFetcher, part, postFile{name: "seek.mkv", data: mkvBytes(37, size)})
		cache := &memSegmentCache{}
		e := newTestEngine(t, f, cache, Options{
			HotBufferBytes: 8 << 20, ReadAheadMin: 1 << 20, ReadAheadMax: 1 << 20,
			// 1 MiB per minute of media: 40 minutes ahead is 40 MiB.
			PlaybackReadAhead: 40 * time.Minute,
			ReadAheadParallel: 16, PrefetchParallel: 8,
		})
		src := openSource(t, e, "seek", doc).(*source)
		src.SetPlaybackDuration(160 * time.Minute)
		playRead(t, src, 2<<20)
		synctest.Wait()
		stalled := f.stalled.Load()
		if stalled < 4 {
			t.Fatalf("old position stalled %d background articles, want at least 4", stalled)
		}

		// Give the new reader a distinct timestamp on the fake clock.
		time.Sleep(time.Nanosecond)
		buf := make([]byte, playPart)
		for off := int64(seek); off < seek+2<<20; off += int64(len(buf)) {
			if _, err := src.ReadAt(buf, off); err != nil {
				t.Fatalf("read at %d: %v", off, err)
			}
		}

		// Advance the fake clock past the stalled run's replan tick, then
		// wait for all runnable work, including cache writes, to settle.
		time.Sleep(playReplan)
		synctest.Wait()

		if got := f.stalled.Load(); got != 0 {
			t.Fatalf("%d articles still stalled at the old position after seeking", got)
		}
		if got := f.canceled.Load(); got < stalled {
			t.Fatalf("canceled %d old articles, want at least %d", got, stalled)
		}
		for _, pc := range src.plan.fetchPieces(seek+8<<20, 16<<20) {
			pf := src.plan.vols[pc.vol]
			for _, i := range pf.slotsFor(pc.off, pc.n) {
				slot := pf.cacheSlot(i)
				if _, ok := cache.Get(src.releaseID, slot); !ok {
					t.Fatalf("new position's buffer fill did not cache segment %d", slot)
				}
			}
		}
	})
}

// With the parallelism left at its defaults the fill keeps fetching in
// batches, PrefetchParallel (4) background articles at once, even when the
// whole fill is smaller than one rolling-window chunk.
func TestPlaybackReadAheadDefaultParallelismKeepsTheBatchFill(t *testing.T) {
	f := &stallFetcher{fakeFetcher: newFakeFetcher(), release: make(chan struct{})}
	released := false
	defer func() {
		if !released {
			close(f.release)
		}
	}()
	doc := post(t, f.fakeFetcher, playPart, postFile{name: "batch.mkv", data: mkvBytes(38, playSize)})
	e := playEngine(t, f, openCache(t, 1<<30))
	if e.rollingPlayAhead() {
		t.Fatal("the default parallelism fills through the rolling window")
	}
	src := openSource(t, e, "batch", doc).(*source)
	src.SetPlaybackDuration(playDuration)
	// 5 MiB ahead of a reader at 1 MiB with a 1 MiB window: a 4 MiB fill.
	playRead(t, src, 1<<20)
	waitFor(t, "the batch's background fetches", func() bool { return f.stalled.Load() >= defaultPrefetchParallel })
	time.Sleep(50 * time.Millisecond)
	if got := f.stalled.Load(); got != defaultPrefetchParallel {
		t.Fatalf("%d background articles at once, want %d as before", got, defaultPrefetchParallel)
	}
	close(f.release)
	released = true
	waitFor(t, "the fill to cover the target", func() bool { return src.BufferedAhead() >= 4<<20 })
}

// A stalled chunk at the front of the rolling window bounds how far the
// window runs ahead of it: at most playMaxSpans chunks are dispatched from
// the stalled one, and the window moves on once it lands.
func TestPlaybackReadAheadWindowIsBoundedBehindAStalledChunk(t *testing.T) {
	const (
		part  = 1 << 20
		size  = 160 << 20
		spans = 8
	)
	f := &slowArticleFetcher{fakeFetcher: newFakeFetcher(), id: postID("bound.mkv", 4), release: make(chan struct{})}
	released := false
	defer func() {
		if !released {
			close(f.release)
		}
	}()
	doc := post(t, f.fakeFetcher, part, postFile{name: "bound.mkv", data: mkvBytes(39, size)})
	cache := openCache(t, 4<<30)
	e := newTestEngine(t, f, cache, Options{
		HotBufferBytes: 8 << 20, ReadAheadMin: 1 << 20, ReadAheadMax: 1 << 20,
		// 1 MiB per minute of media: 120 minutes ahead is 120 MiB.
		PlaybackReadAhead: 120 * time.Minute,
		ReadAheadParallel: 16, PrefetchParallel: 8,
	})
	e.playMaxSpans = spans
	src := openSource(t, e, "bound", doc).(*source)
	src.SetPlaybackDuration(160 * time.Minute)
	// The fill starts at most 3 MiB in (the reader's 2 MiB plus its 1 MiB
	// window; earlier if it starts while the reader is still reading), so
	// part 4, the slow one, is in its first chunk, and 8 chunks of 4 MiB end
	// at most 35 MiB in: part 35, or 36 when an article straddles the end.
	playRead(t, src, 2<<20)
	waitFor(t, "the slow article to stall", f.stalled.Load)
	highest := func() int {
		for n := size / part; n > 0; n-- {
			if f.calls(postID("bound.mkv", n)) > 0 {
				return n
			}
		}
		return 0
	}
	// Wait until the window stops moving.
	last, since := highest(), time.Now()
	waitFor(t, "the window to stop behind the slow article", func() bool {
		if h := highest(); h != last {
			last, since = h, time.Now()
		}
		return time.Since(since) > 300*time.Millisecond
	})
	if !f.stalled.Load() {
		t.Fatal("the slow article finished early; the test proved nothing")
	}
	if last > 36 {
		t.Fatalf("fetched up to part %d while the front stalled, past the %d-chunk bound", last, spans)
	}
	if last < 30 {
		t.Fatalf("fetched only up to part %d: the window did not run ahead of the slow article", last)
	}
	close(f.release)
	released = true
	waitFor(t, "coverage past the bound once the slow article lands", func() bool { return src.BufferedAhead() >= 96<<20 })
}

// A reader that plays past a chunk still in flight (a slow article) leaves it
// behind: the chunk is canceled and no longer holds coverage back.
func TestPlaybackReadAheadReaderPassingAStalledChunk(t *testing.T) {
	const (
		part = 1 << 20
		size = 160 << 20
	)
	f := &slowArticleFetcher{fakeFetcher: newFakeFetcher(), id: postID("pass.mkv", 4), release: make(chan struct{})}
	defer close(f.release)
	doc := post(t, f.fakeFetcher, part, postFile{name: "pass.mkv", data: mkvBytes(41, size)})
	cache := openCache(t, 4<<30)
	e := newTestEngine(t, f, cache, Options{
		HotBufferBytes: 8 << 20, ReadAheadMin: 1 << 20, ReadAheadMax: 1 << 20,
		PlaybackReadAhead: 40 * time.Minute, // 40 MiB at 1 MiB per minute
		ReadAheadParallel: 16, PrefetchParallel: 8,
	})
	src := openSource(t, e, "pass", doc).(*source)
	src.SetPlaybackDuration(160 * time.Minute)
	playRead(t, src, 2<<20)
	waitFor(t, "the slow article to stall", f.stalled.Load)
	// Play on past it: the viewer's own reads fetch part 4 on the live lane.
	buf := make([]byte, playPart)
	for off := int64(2 << 20); off < 12<<20; off += int64(len(buf)) {
		if _, err := src.ReadAt(buf, off); err != nil {
			t.Fatalf("read at %d: %v", off, err)
		}
	}
	waitFor(t, "coverage ahead of the reader", func() bool { return src.BufferedAhead() >= 8<<20 })
	waitFor(t, "the passed chunk to be canceled", f.canceled.Load)
}

// scriptedFetcher scripts background (PriorityPrefetch) articles: those in
// fail wait for failNow and then fail with a transient provider error, those
// in stall wait for cancellation. Everything else is served at once.
type scriptedFetcher struct {
	*fakeFetcher
	fail, stall map[string]bool
	failNow     chan struct{}
	waiting     atomic.Int64 // articles of fail waiting for failNow
	stalled     atomic.Int64 // articles of stall waiting now
	canceled    atomic.Int64
}

func newScriptedFetcher() *scriptedFetcher {
	return &scriptedFetcher{fakeFetcher: newFakeFetcher(), fail: map[string]bool{}, stall: map[string]bool{}, failNow: make(chan struct{})}
}

func (f *scriptedFetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	if prio == core.PriorityPrefetch && f.fail[id] {
		f.waiting.Add(1)
		defer f.waiting.Add(-1)
		select {
		case <-f.failNow:
			return nil, core.ArticlePart{}, errors.New("provider down")
		case <-ctx.Done():
			f.canceled.Add(1)
			return nil, core.ArticlePart{}, ctx.Err()
		}
	}
	if prio == core.PriorityPrefetch && f.stall[id] {
		f.stalled.Add(1)
		<-ctx.Done()
		f.stalled.Add(-1)
		f.canceled.Add(1)
		return nil, core.ArticlePart{}, ctx.Err()
	}
	return f.fakeFetcher.BodyPart(ctx, id, groups, prio)
}

func rollingEngine(t *testing.T, f core.ArticleFetcher, cache core.SegmentCache) *Engine {
	t.Helper()
	return newTestEngine(t, f, cache, Options{
		HotBufferBytes: 8 << 20, ReadAheadMin: 1 << 20, ReadAheadMax: 1 << 20,
		PlaybackReadAhead: 40 * time.Minute, // 40 MiB at 1 MiB per minute
		ReadAheadParallel: 16, PrefetchParallel: 8, Retries: -1,
	})
}

// A chunk that fails ends the run at once: the other chunks are canceled
// instead of holding provider connections until they finish.
func TestPlaybackReadAheadFailedChunkCancelsTheOthers(t *testing.T) {
	const part = 1 << 20
	f := newScriptedFetcher()
	f.fail[postID("fail.mkv", 4)] = true
	for n := 8; n <= 48; n++ {
		f.stall[postID("fail.mkv", n)] = true
	}
	doc := post(t, f.fakeFetcher, part, postFile{name: "fail.mkv", data: mkvBytes(43, 160<<20)})
	e := rollingEngine(t, f, openCache(t, 4<<30))
	src := openSource(t, e, "fail", doc).(*source)
	src.SetPlaybackDuration(160 * time.Minute)
	playRead(t, src, 2<<20)
	waitFor(t, "the failing chunk and stalled ones in flight", func() bool { return f.waiting.Load() == 1 && f.stalled.Load() >= 4 })
	close(f.failNow)
	waitFor(t, "the other chunks to be canceled", func() bool { return f.stalled.Load() == 0 })
}

// A reader that stops being read (paused past playIdle) releases its run's
// chunks at once instead of holding the loop until they finish.
func TestPlaybackReadAheadIdleReaderReleasesItsChunks(t *testing.T) {
	const part = 1 << 20
	f := &staleRegionFetcher{fakeFetcher: newFakeFetcher(), stall: map[string]bool{}}
	for n := 1; n <= 64; n++ {
		f.stall[postID("idle.mkv", n)] = true
	}
	doc := post(t, f.fakeFetcher, part, postFile{name: "idle.mkv", data: mkvBytes(46, 160<<20)})
	e := rollingEngine(t, f, openCache(t, 4<<30))
	src := openSource(t, e, "idle", doc).(*source)
	src.SetPlaybackDuration(160 * time.Minute)
	playRead(t, src, 2<<20)
	waitFor(t, "the run's chunks to stall", func() bool { return f.stalled.Load() >= 4 })
	src.mu.Lock()
	for _, c := range src.cursors {
		c.used = time.Now().Add(-2 * playIdle) // paused
	}
	src.mu.Unlock()
	waitFor(t, "the paused reader's chunks to be canceled", func() bool { return f.stalled.Load() == 0 })
}

// A failure followed by a stalled article in the same chunk still ends the
// run at once: the chunk stops at the failure instead of waiting for the
// stalled article, and the run's other chunks are canceled.
func TestPlaybackReadAheadFailureBeforeAStallInItsChunk(t *testing.T) {
	const part = 1 << 20
	f := newScriptedFetcher()
	// The fill starts 3 MiB in: its first chunk is parts 4 to 7.
	f.fail[postID("failstall.mkv", 4)] = true
	f.stall[postID("failstall.mkv", 5)] = true
	for n := 8; n <= 48; n++ {
		f.stall[postID("failstall.mkv", n)] = true
	}
	doc := post(t, f.fakeFetcher, part, postFile{name: "failstall.mkv", data: mkvBytes(47, 160<<20)})
	e := rollingEngine(t, f, openCache(t, 4<<30))
	src := openSource(t, e, "failstall", doc).(*source)
	src.SetPlaybackDuration(160 * time.Minute)
	playRead(t, src, 2<<20)
	waitFor(t, "the failing chunk and stalled ones in flight", func() bool { return f.waiting.Load() == 1 && f.stalled.Load() >= 4 })
	close(f.failNow)
	waitFor(t, "every chunk to end", func() bool { return f.stalled.Load() == 0 })
	if n := f.calls(postID("failstall.mkv", 5)); n != 0 {
		t.Fatalf("the article after the failure was fetched %d times", n)
	}
}

// With the parallelism left at its defaults a seek cancels the batch of the
// old position too: the new position is filled while the old position's
// articles would still hang.
func TestPlaybackReadAheadSeekCancelsTheBatchOfTheOldPosition(t *testing.T) {
	const (
		part = 1 << 20
		size = 160 << 20
		seek = 100 << 20
	)
	f := &staleRegionFetcher{fakeFetcher: newFakeFetcher(), stall: map[string]bool{}}
	for n := 1; n <= seek/part; n++ {
		f.stall[postID("seekbatch.mkv", n)] = true
	}
	doc := post(t, f.fakeFetcher, part, postFile{name: "seekbatch.mkv", data: mkvBytes(48, size)})
	cache := openCache(t, 4<<30)
	e := newTestEngine(t, f, cache, Options{
		HotBufferBytes: 8 << 20, ReadAheadMin: 1 << 20, ReadAheadMax: 1 << 20,
		PlaybackReadAhead: 40 * time.Minute, // 40 MiB at 1 MiB per minute
	})
	if e.rollingPlayAhead() {
		t.Fatal("the default parallelism fills through the rolling window")
	}
	src := openSource(t, e, "seekbatch", doc).(*source)
	src.SetPlaybackDuration(160 * time.Minute)
	playRead(t, src, 2<<20)
	waitFor(t, "the old position's batch to hang", func() bool { return f.stalled.Load() >= defaultPrefetchParallel })

	buf := make([]byte, playPart)
	for off := int64(seek); off < seek+2<<20; off += int64(len(buf)) {
		if _, err := src.ReadAt(buf, off); err != nil {
			t.Fatalf("read at %d: %v", off, err)
		}
	}
	waitFor(t, "the new position's buffer fill", func() bool { return onDisk(src, cache, seek+8<<20, 16<<20) })
	waitFor(t, "the old position's batch to be canceled", func() bool { return f.stalled.Load() == 0 })
	if f.canceled.Load() == 0 {
		t.Fatal("no article of the old position was canceled")
	}
}

// heldCache holds the disk writes of the segments hold picks until release,
// counting how many wait at once.
type heldCache struct {
	*segcache.Cache
	hold          func(segment int) bool
	release       chan struct{}
	held, maxHeld atomic.Int64
}

func (c *heldCache) Put(releaseID string, segment int, data []byte) error {
	return c.PutParts(releaseID, segment, nil, data)
}

func (c *heldCache) PutParts(releaseID string, segment int, head, data []byte) error {
	if c.hold(segment) {
		n := c.held.Add(1)
		for m := c.maxHeld.Load(); n > m && !c.maxHeld.CompareAndSwap(m, n); m = c.maxHeld.Load() {
		}
		<-c.release
		c.held.Add(-1)
	}
	return c.Cache.PutParts(releaseID, segment, head, data)
}

// A seek cancels the old position's article fetches, but not a cache write
// already under way: the fill waits for it before its slot is free again, so
// quick seeks over a slow disk never hold more writes than the fill's slots.
func TestPlaybackReadAheadSeeksKeepCacheWritesInsideTheSlots(t *testing.T) {
	const (
		part = 1 << 20
		size = 160 << 20
	)
	positions := []int64{0, 40 << 20, 80 << 20, 120 << 20}
	f := newFakeFetcher()
	doc := post(t, f, part, postFile{name: "writes.mkv", data: mkvBytes(49, size)})
	cache := &heldCache{Cache: openCache(t, 4<<30), release: make(chan struct{})}
	// Hold the buffer fill's writes: not what the reader itself reads at a
	// position (with its in-memory window), and not the end of the file.
	cache.hold = func(segment int) bool {
		off := int64(segment) * part
		for _, p := range positions {
			if off >= p && off < p+4<<20 {
				return false
			}
		}
		return off < size-8<<20
	}
	released := false
	defer func() {
		if !released {
			close(cache.release)
		}
	}()
	e := newTestEngine(t, f, cache, Options{
		HotBufferBytes: 8 << 20, ReadAheadMin: 1 << 20, ReadAheadMax: 1 << 20,
		PlaybackReadAhead: 40 * time.Minute, // 40 MiB at 1 MiB per minute
		// The rolling window with two slots.
		ReadAheadParallel: 16, PrefetchParallel: 2,
	})
	src := openSource(t, e, "writes", doc).(*source)
	slots := int64(max(1, min(e.prefetchParallel(), src.raLimit()/2)))
	if slots != 2 {
		t.Fatalf("the fill has %d slots, want 2", slots)
	}
	src.SetPlaybackDuration(160 * time.Minute)
	playRead(t, src, 2<<20)
	waitFor(t, "the fill's writes to be held", func() bool { return cache.held.Load() == slots })

	buf := make([]byte, playPart)
	for _, p := range positions[1:] {
		for off := p; off < p+2<<20; off += int64(len(buf)) {
			if _, err := src.ReadAt(buf, off); err != nil {
				t.Fatalf("read at %d: %v", off, err)
			}
		}
		// Long enough for a run to notice the seek (playReplan) and start
		// the next one.
		time.Sleep(playReplan + 200*time.Millisecond)
	}
	if got := cache.maxHeld.Load(); got > slots {
		t.Fatalf("%d cache writes held at once across seeks, the fill has %d slots", got, slots)
	}
	close(cache.release)
	released = true
	last := positions[len(positions)-1]
	waitFor(t, "the last position's buffer fill", func() bool { return onDisk(src, cache.Cache, last+8<<20, 16<<20) })
}
