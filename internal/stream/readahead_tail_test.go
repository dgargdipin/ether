package stream

import (
	"bytes"
	"context"
	"errors"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// tailLaneFetcher holds each priority lane's fetch at a gate. A lane whose
// context ends first reports
// the cause and still waits for its gate before returning the article: the
// copy already on the wire arrives late.
type tailLaneFetcher struct {
	*fakeFetcher
	gates   [3]chan struct{}
	opened  [3]sync.Once
	started chan core.Priority
	causes  chan error
	fail    [3]error // a lane's fetch fails with this once its gate opens
}

func newTailLaneFetcher() *tailLaneFetcher {
	f := &tailLaneFetcher{fakeFetcher: newFakeFetcher(), started: make(chan core.Priority, 8), causes: make(chan error, 8)}
	for i := range f.gates {
		f.gates[i] = make(chan struct{})
	}
	return f
}

func (f *tailLaneFetcher) open(p core.Priority) { f.opened[p].Do(func() { close(f.gates[p]) }) }

func (f *tailLaneFetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	f.started <- prio
	select {
	case <-f.gates[prio]:
	case <-ctx.Done():
		f.causes <- context.Cause(ctx)
		<-f.gates[prio]
	}
	if err := f.fail[prio]; err != nil {
		return nil, core.ArticlePart{}, err
	}
	return f.fakeFetcher.BodyPart(context.Background(), id, groups, prio)
}

type countingCache struct {
	memSegmentCache
	puts     atomic.Int32
	panicPut atomic.Bool // the next Put panics
	failPut  atomic.Bool // the next Put fails
	// writing, when set, is signalled at each Put, which then waits for
	// written.
	writing, written chan struct{}
}

func (c *countingCache) Put(id string, seg int, b []byte) error {
	c.puts.Add(1)
	if c.panicPut.CompareAndSwap(true, false) {
		panic("cache put")
	}
	if c.failPut.CompareAndSwap(true, false) {
		return errors.New("cache full")
	}
	if c.writing != nil {
		c.writing <- struct{}{}
		<-c.written
	}
	return c.memSegmentCache.Put(id, seg, b)
}

type segResult struct {
	seg *segData
	err error
}

// raTailFetcher reports 7 read-ahead connections and slots for 14 (gate
// open) or 7 (gate closed).
type raTailFetcher struct {
	*tailLaneFetcher
	slots atomic.Int32
}

func (f *raTailFetcher) ReadAheadConnections() int { return 7 }
func (f *raTailFetcher) ReadAheadSlots() int       { return int(f.slots.Load()) }

// raMeters holds each test engine's read-ahead meter: an established reader
// alone on the engine, so with the gate open every read-ahead fetch through
// it is granted a slot past the connection share (raised).
var raMeters sync.Map // *Engine -> *deliveryMeter

func tailFixture(t *testing.T) (*tailLaneFetcher, *countingCache, *Engine, *release, *postedFile) {
	return tailFixtureGate(t, true)
}

func tailFixtureGate(t *testing.T, open bool) (*tailLaneFetcher, *countingCache, *Engine, *release, *postedFile) {
	t.Helper()
	f := newTailLaneFetcher()
	rf := &raTailFetcher{tailLaneFetcher: f}
	rf.slots.Store(7)
	if open {
		rf.slots.Store(14)
	}
	doc := post(t, f.fakeFetcher, 1024, postFile{name: "priority.mkv", data: mkvBytes(9, 1024)})
	cache := &countingCache{}
	e := newTestEngine(t, rf, cache, Options{Retries: -1, ReadAheadParallel: 16})
	rel, err := e.acquire(doc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.release(rel) })
	src := &source{e: e, rel: rel}
	src.meter.owner = src
	setCursors(src, playMinConsumed)
	raMeters.Store(e, &src.meter)
	t.Cleanup(func() { raMeters.Delete(e) })
	t.Cleanup(func() {
		for p := range f.gates {
			f.open(core.Priority(p))
		}
	})
	// A live read does not wait for the read-ahead copy: it fetches its own
	// at once, as when the hedge delay runs out.
	e.hedgeDelay = 0
	return f, cache, e, rel, rel.files[0]
}

func fetchLane(e *Engine, rel *release, pf *postedFile, p core.Priority) <-chan segResult {
	out := make(chan segResult, 1)
	go func() {
		fo := fetchOpts{cacheID: "rel"}
		if m, ok := raMeters.Load(e); ok && p == core.PriorityReadahead {
			fo.meter = m.(*deliveryMeter)
		}
		seg, err := e.segment(context.Background(), rel, pf, 0, p, fo)
		if err == nil && !bytes.Equal(seg.data, mkvBytes(9, 1024)) {
			err = errors.New("wrong decoded bytes")
		}
		out <- segResult{seg, err}
	}()
	return out
}

func gotSeg(t *testing.T, ch <-chan segResult, what string) *segData {
	t.Helper()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("%s: %v", what, r.err)
		}
		return r.seg
	case <-time.After(3 * time.Second):
		t.Fatalf("%s: not published", what)
	}
	return nil
}

func gotErr(t *testing.T, ch <-chan segResult, what string) error {
	t.Helper()
	select {
	case r := <-ch:
		if r.err == nil {
			t.Fatalf("%s: no error", what)
		}
		return r.err
	case <-time.After(3 * time.Second):
		t.Fatalf("%s: not published", what)
	}
	return nil
}

func gotCause(t *testing.T, f *tailLaneFetcher, what string) {
	t.Helper()
	select {
	case err := <-f.causes:
		if !errors.Is(err, core.ErrArticleSuperseded) {
			t.Fatalf("%s cancelled with %v, want the superseded cause", what, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("%s fetch not cancelled", what)
	}
}

// When a live read fetches its own copy beside a read-ahead copy (one queued
// second on a socket, or one it stopped waiting for), the first validated
// copy is published once, to both flights; the later copy is discarded: it
// neither replaces the hot entry nor writes the disk cache again. Both
// fetches are sent, as before. Both orders are forced with gates, without
// timing.
func TestLateDuplicateReplyPublishedOnce(t *testing.T) {
	publishedOnce(t, startBoth)
}

// A live read that found no read-ahead flight and paused before registering
// its own, while the read-ahead copy was registered and sent, is still
// published once with it, in either order.
func TestLiveRegisteredAfterCopySentPublishedOnce(t *testing.T) {
	publishedOnce(t, func(t *testing.T, f *tailLaneFetcher, e *Engine, rel *release, pf *postedFile) (ahead, live <-chan segResult) {
		paused, resume := make(chan struct{}), make(chan struct{})
		// The live read goes back to wait on the read-ahead copy (for the
		// fixture's zero hedge delay) before fetching its own: pause once.
		var once sync.Once
		e.testHook = func(at hookPoint, p core.Priority) {
			if at == hookAfterHedge {
				once.Do(func() {
					close(paused)
					<-resume
				})
			}
		}
		live = fetchLane(e, rel, pf, core.PriorityLive)
		<-paused
		ahead = fetchLane(e, rel, pf, core.PriorityReadahead)
		waitLane(t, f.started, core.PriorityReadahead)
		close(resume)
		waitLane(t, f.started, core.PriorityLive)
		return ahead, live
	})
}

// startBoth starts the read-ahead copy, then a live read beside it.
func startBoth(t *testing.T, f *tailLaneFetcher, e *Engine, rel *release, pf *postedFile) (ahead, live <-chan segResult) {
	ahead = fetchLane(e, rel, pf, core.PriorityReadahead)
	waitLane(t, f.started, core.PriorityReadahead)
	live = fetchLane(e, rel, pf, core.PriorityLive)
	waitLane(t, f.started, core.PriorityLive)
	return ahead, live
}

func publishedOnce(t *testing.T, start func(*testing.T, *tailLaneFetcher, *Engine, *release, *postedFile) (ahead, live <-chan segResult)) {
	for _, liveFirst := range []bool{true, false} {
		name := "speculative first"
		if liveFirst {
			name = "live first"
		}
		t.Run(name, func(t *testing.T) {
			f, cache, e, rel, pf := tailFixture(t)
			ahead, live := start(t, f, e, rel, pf)

			first, second := core.PriorityReadahead, core.PriorityLive
			firstCh, secondCh := ahead, live
			if liveFirst {
				first, second = second, first
				firstCh, secondCh = secondCh, firstCh
			}
			f.open(first)
			won := gotSeg(t, firstCh, "first copy")
			// The other flight gets the same bytes while its own fetch is
			// still held, and that fetch is told why it was cancelled.
			if got := gotSeg(t, secondCh, "the other flight"); got != won {
				t.Fatal("the other flight was given a different copy")
			}
			gotCause(t, f, "the losing")
			f.open(second) // its late reply arrives
			// Drain both flights, including their disk writes. Close also
			// empties the local hot buffer, which we still need to inspect.
			e.wg.Wait()
			if n := cache.puts.Load(); n != 1 {
				t.Fatalf("disk cache written %d times, want once", n)
			}
			hot, ok := e.hot.get(segKey{rel.digest, pf.cacheSlot(0)})
			if !ok || hot != won {
				t.Fatal("hot entry is not the first published copy")
			}
		})
	}
}

// With the gate closed nothing is raised: a live read beside a read-ahead copy
// fetches and publishes on its own and both lanes stay independent, as
// before: both copies are published to their own waiters and written.
func TestUnraisedLanesIndependent(t *testing.T) {
	f, cache, e, rel, pf := tailFixtureGate(t, false)
	ahead := fetchLane(e, rel, pf, core.PriorityReadahead)
	waitLane(t, f.started, core.PriorityReadahead)
	live := fetchLane(e, rel, pf, core.PriorityLive)
	waitLane(t, f.started, core.PriorityLive)
	f.open(core.PriorityLive)
	won := gotSeg(t, live, "live read")
	select {
	case r := <-ahead:
		t.Fatalf("read-ahead completed by the live copy (%v)", r.err)
	default:
	}
	f.open(core.PriorityReadahead)
	if got := gotSeg(t, ahead, "read-ahead"); got == won {
		t.Fatal("read-ahead was given the live copy")
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-f.causes:
		t.Fatalf("a copy was cancelled (%v); want both fetched as before", err)
	default:
	}
	if n := cache.puts.Load(); n != 2 {
		t.Fatalf("disk cache written %d times, want twice as before", n)
	}
}

// A read-ahead copy waiting for a slot past the connection share when a live
// copy publishes is not yet raised, so it is not settled then. When it is
// granted the slot after the live flight left the map and the hot buffer
// dropped the article (while it is written, after, or with the disk copy gone
// too), it takes the published article: no BODY is sent and nothing is
// written twice.
func TestRaisedGrantTakesPublishedArticle(t *testing.T) {
	for _, mode := range []string{"while written", "after written", "dropped from disk"} {
		written := mode != "while written"
		t.Run(mode, func(t *testing.T) {
			f, cache, e, rel, pf := tailFixture(t)
			meter, held := holdReadAheadSlots(t, e)
			cache.writing, cache.written = make(chan struct{}, 2), make(chan struct{})
			ahead := fetchLane(e, rel, pf, core.PriorityReadahead)
			for waiting := false; !waiting; runtime.Gosched() {
				meter.budgetMu.Lock()
				waiting = meter.readaheadWait > 0
				meter.budgetMu.Unlock()
			}
			live := fetchLane(e, rel, pf, core.PriorityLive)
			waitLane(t, f.started, core.PriorityLive)
			f.open(core.PriorityLive)
			won := gotSeg(t, live, "live read")
			<-cache.writing
			e.hot.dropRelease(rel.digest)
			if written {
				close(cache.written)
				for done := false; !done; runtime.Gosched() {
					e.mu.Lock()
					done = len(e.persisting) == 0
					e.mu.Unlock()
				}
			}
			if mode == "dropped from disk" {
				cache.mu.Lock()
				clear(cache.segs)
				cache.mu.Unlock()
			}
			f.open(core.PriorityReadahead)
			(*held)[0]() // a slot frees
			*held = (*held)[1:]
			if got := gotSeg(t, ahead, "read-ahead"); got.data == nil || !bytes.Equal(got.data, won.data) {
				t.Fatal("read-ahead was not given the published article")
			}
			if !written {
				close(cache.written)
			}
			if err := e.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-f.started:
				t.Fatal("the read-ahead BODY was sent")
			default:
			}
			if n := cache.puts.Load(); n != 1 {
				t.Fatalf("disk cache written %d times, want once", n)
			}
		})
	}
}

// A reader that paused before registering, while the only flight published,
// left the map and is still writing the disk cache, finds the article after
// the hot buffer dropped it: it starts no fetch and nothing is written twice.
func TestReaderFindsArticleWhileItIsWritten(t *testing.T) {
	f, cache, e, rel, pf := tailFixture(t)
	cache.writing, cache.written = make(chan struct{}, 2), make(chan struct{})
	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.testHook = func(at hookPoint, p core.Priority) {
		if at == hookAfterHedge {
			once.Do(func() {
				close(paused)
				<-resume
			})
		}
	}
	reader := fetchLane(e, rel, pf, core.PriorityLive)
	<-paused
	ahead := fetchLane(e, rel, pf, core.PriorityReadahead)
	waitLane(t, f.started, core.PriorityReadahead)
	f.open(core.PriorityReadahead)
	won := gotSeg(t, ahead, "read-ahead")
	<-cache.writing
	e.hot.dropRelease(rel.digest)
	f.open(core.PriorityLive)
	close(resume)
	got := gotSeg(t, reader, "reader")
	close(cache.written)
	if got != won {
		t.Fatal("reader was given another copy")
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.started:
		t.Fatal("the reader fetched the article again")
	default:
	}
	if n := cache.puts.Load(); n != 1 {
		t.Fatalf("disk cache written %d times, want once", n)
	}
}

// A copy that failed is settled by its peer's validated article while it is
// between its fetch and publishing: it then publishes nothing, the waiter on
// it gets the peer's bytes, and the engine keeps serving.
func TestFailedCopySettledBeforePublishing(t *testing.T) {
	f, cache, e, rel, pf := tailFixture(t)
	f.fail[core.PriorityReadahead] = core.ErrArticleCorrupt
	inGap := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	e.testHook = func(at hookPoint, p core.Priority) {
		if at == hookBeforePublish && p == core.PriorityReadahead {
			close(inGap)
			<-resume
		}
	}
	ahead := fetchLane(e, rel, pf, core.PriorityReadahead)
	waitLane(t, f.started, core.PriorityReadahead)
	live := fetchLane(e, rel, pf, core.PriorityLive)
	waitLane(t, f.started, core.PriorityLive)

	f.open(core.PriorityReadahead) // the read-ahead copy fails ...
	select {
	case <-inGap: // ... and stops before publishing
	case <-time.After(3 * time.Second):
		t.Fatal("failed copy did not reach publishing")
	}
	f.open(core.PriorityLive)
	won := gotSeg(t, live, "live copy")
	if got := gotSeg(t, ahead, "read-ahead waiter"); got != won {
		t.Fatal("read-ahead waiter was given another copy")
	}
	release()

	served := make(chan error, 1)
	go func() {
		_, err := e.segment(context.Background(), rel, pf, 0, core.PriorityLive, fetchOpts{cacheID: "rel"})
		served <- err
	}()
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("next read: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("engine stopped serving after the failed copy returned")
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if n := cache.puts.Load(); n != 1 {
		t.Fatalf("disk cache written %d times, want once", n)
	}
}

// When both copies fail, neither settles the other: each waiter gets its own
// copy's error.
func TestBothCopiesFailEachOnce(t *testing.T) {
	f, cache, e, rel, pf := tailFixture(t)
	f.fail[core.PriorityReadahead] = core.ErrArticleCorrupt
	f.fail[core.PriorityLive] = core.ErrArticleCorrupt
	ahead := fetchLane(e, rel, pf, core.PriorityReadahead)
	waitLane(t, f.started, core.PriorityReadahead)
	live := fetchLane(e, rel, pf, core.PriorityLive)
	waitLane(t, f.started, core.PriorityLive)
	f.open(core.PriorityReadahead)
	gotErr(t, ahead, "read-ahead copy")
	f.open(core.PriorityLive)
	gotErr(t, live, "live copy")
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if n := cache.puts.Load(); n != 0 {
		t.Fatalf("disk cache written %d times, want never", n)
	}
}

// Two adjacent reads on one cursor that complete out of order both count, and
// overlapping completions count their shared bytes once.
func TestDeliveredCreditsOutOfOrderReads(t *testing.T) {
	s := &source{}
	c := &cursor{consumed: 64 << 20}
	s.noteDelivered(c, 8<<20, 8<<20) // the second read completes first
	s.noteDelivered(c, 0, 8<<20)
	if c.delivered != 16<<20 {
		t.Fatalf("delivered %d MiB, want 16", c.delivered>>20)
	}
	s.noteDelivered(c, 4<<20, 16<<20) // 12 MiB already counted
	if c.delivered != 20<<20 {
		t.Fatalf("overlap: delivered %d MiB, want 20", c.delivered>>20)
	}
	// Past the span bound the lowest gap is given up as counted, never
	// counted twice.
	c = &cursor{consumed: 64 << 20}
	for k := range int64(cursorSpans + 2) {
		s.noteDelivered(c, k*2<<20, 1<<20)
	}
	if len(c.spans) > cursorSpans {
		t.Fatalf("%d spans kept, bound %d", len(c.spans), cursorSpans)
	}
	before := c.delivered
	s.noteDelivered(c, 1<<20, 1<<20) // the first gap
	if c.delivered != before {
		t.Fatalf("merged gap counted: %d -> %d", before, c.delivered)
	}
}

// "Sequential bytes read" counts each byte once per cursor: a cancelled
// 16 MiB read followed by sixteen rereads of its last MiB is 1 MiB, not 16.
func TestEstablishedReaderCountsBytesOnce(t *testing.T) {
	f := newFakeFetcher()
	doc := post(t, f, 384<<10, postFile{name: "a.mkv", data: mkvBytes(77, 18<<20)})
	e := newTestEngine(t, f, nil, Options{ReadAheadParallel: 2})
	s := openSource(t, e, "a", doc).(*source)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.ReadAtContext(cancelled, make([]byte, playMinConsumed), 0); err == nil {
		t.Fatal("cancelled read succeeded")
	}
	mib := make([]byte, 1<<20)
	for range 16 {
		if _, err := s.ReadAtContext(context.Background(), mib, playMinConsumed-1<<20); err != nil {
			t.Fatal(err)
		}
	}
	if s.establishedReader() {
		t.Fatal("rereads of one MiB qualified the cursor")
	}

	// A reader that reads 16 MiB in order does qualify.
	s = openSource(t, e, "b", doc).(*source)
	for off := int64(0); off < playMinConsumed; off += 1 << 20 {
		if _, err := s.ReadAtContext(context.Background(), mib, off); err != nil {
			t.Fatal(err)
		}
	}
	if !s.establishedReader() {
		t.Fatal("sequential reads did not qualify the cursor")
	}
}

// A third live reader that saw the live flight and paused while the
// read-ahead copy won finds the winner in the hot buffer when it resumes: it
// gets those bytes and starts no fetch of its own.
func TestThirdReaderFindsWinnerHot(t *testing.T) {
	f, cache, e, rel, pf := tailFixture(t)
	ahead := fetchLane(e, rel, pf, core.PriorityReadahead)
	waitLane(t, f.started, core.PriorityReadahead)
	live := fetchLane(e, rel, pf, core.PriorityLive)
	waitLane(t, f.started, core.PriorityLive)

	paused, published := make(chan struct{}), make(chan struct{})
	resumeReader, resumeWinner := make(chan struct{}), make(chan struct{})
	releaseReader := sync.OnceFunc(func() { close(resumeReader) })
	releaseWinner := sync.OnceFunc(func() { close(resumeWinner) })
	t.Cleanup(releaseReader)
	t.Cleanup(releaseWinner)
	e.testHook = func(at hookPoint, p core.Priority) {
		switch {
		case at == hookAfterHedge && p == core.PriorityLive:
			close(paused)
			<-resumeReader
		case at == hookAfterPublish && p == core.PriorityReadahead:
			close(published)
			<-resumeWinner
		}
	}
	third := fetchLane(e, rel, pf, core.PriorityLive)
	select {
	case <-paused: // it saw the live flight
	case <-time.After(3 * time.Second):
		t.Fatal("third reader did not pass the hedge")
	}
	f.open(core.PriorityReadahead) // the read-ahead copy wins
	select {
	case <-published:
	case <-time.After(3 * time.Second):
		t.Fatal("winner did not publish")
	}
	// The live flight was settled with the winner's bytes.
	won := gotSeg(t, live, "live read")
	releaseReader()
	f.open(core.PriorityLive)
	if got := gotSeg(t, third, "third reader"); got != won {
		t.Fatal("third reader was given another copy")
	}
	releaseWinner()
	if got := gotSeg(t, ahead, "read-ahead"); got != won {
		t.Fatal("read-ahead was given another copy")
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if n := cache.puts.Load(); n != 1 {
		t.Fatalf("disk cache written %d times, want once", n)
	}
}

// A durable prefetch that joined a raised read-ahead flight settled by a live
// copy reports success only once the live copy is on disk: it does not find
// the disk empty and write the article again.
func TestPrefetchJoinedToSettledCopyWritesOnce(t *testing.T) {
	f, cache, e, rel, pf := tailFixture(t)
	cache.writing, cache.written = make(chan struct{}, 2), make(chan struct{})
	waiting := make(chan struct{}, 1)
	e.testHook = func(at hookPoint, p core.Priority) {
		if at == hookSettledWait && p == core.PriorityReadahead {
			waiting <- struct{}{}
		}
	}
	ahead := fetchLane(e, rel, pf, core.PriorityReadahead)
	waitLane(t, f.started, core.PriorityReadahead)
	global := pf.cacheSlot(0)
	pre, returned := make(chan error, 1), make(chan struct{})
	go func() {
		seg, err := e.segment(context.Background(), rel, pf, 0, core.PriorityPrefetch, fetchOpts{cacheID: "rel", noHot: true})
		close(returned)
		// As disk play-ahead does: write it if it is not on disk yet.
		if _, ok := cache.Get("rel", global); err == nil && !ok {
			err = cache.Put("rel", global, encodeSegment(seg))
		}
		pre <- err
	}()
	waitFlightWaiters(t, e, rel, pf, core.PriorityReadahead, 2)
	live := fetchLane(e, rel, pf, core.PriorityLive)
	waitLane(t, f.started, core.PriorityLive)
	f.open(core.PriorityLive)
	won := gotSeg(t, live, "live read")
	if got := gotSeg(t, ahead, "read-ahead"); got != won {
		t.Fatal("read-ahead was given another copy")
	}
	<-cache.writing // the live copy's write is held
	f.open(core.PriorityReadahead)
	select {
	case <-waiting: // the settled flight waits for the live copy's write
	case <-returned: // the prefetch finished while the write was held
	case <-time.After(3 * time.Second):
		t.Fatal("settled flight neither waited nor finished")
	}
	close(cache.written)
	select {
	case err := <-pre:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("prefetch did not finish")
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if n := cache.puts.Load(); n != 1 {
		t.Fatalf("disk cache written %d times, want once", n)
	}
}

// A disk write that panics still releases the article kept for readers while
// it is written.
func TestPersistingReleasedAfterPutPanic(t *testing.T) {
	f, cache, e, rel, pf := tailFixture(t)
	cache.panicPut.Store(true)
	ahead := fetchLane(e, rel, pf, core.PriorityReadahead)
	waitLane(t, f.started, core.PriorityReadahead)
	f.open(core.PriorityReadahead)
	gotSeg(t, ahead, "read-ahead")
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	n := len(e.persisting)
	e.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d articles still kept after the write ended", n)
	}
}

// With the gate closed, a reader that paused before registering, while the
// only flight published and is writing, still takes the article being
// written after the hot buffer dropped it: one BODY, one write.
func TestUnraisedReaderTakesArticleBeingWrittenAfterEviction(t *testing.T) {
	f, cache, e, rel, pf := tailFixtureGate(t, false)
	cache.writing, cache.written = make(chan struct{}, 2), make(chan struct{})
	written := sync.OnceFunc(func() { close(cache.written) })
	t.Cleanup(written)
	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.testHook = func(at hookPoint, p core.Priority) {
		if at == hookAfterHedge {
			once.Do(func() {
				close(paused)
				<-resume
			})
		}
	}
	reader := fetchLane(e, rel, pf, core.PriorityLive)
	<-paused
	ahead := fetchLane(e, rel, pf, core.PriorityReadahead)
	waitLane(t, f.started, core.PriorityReadahead)
	f.open(core.PriorityReadahead)
	won := gotSeg(t, ahead, "read-ahead")
	<-cache.writing
	e.hot.dropRelease(rel.digest)
	close(resume)
	if got := gotSeg(t, reader, "reader"); got.data == nil || !bytes.Equal(got.data, won.data) {
		t.Fatal("the reader was not given the article being written")
	}
	written()
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.started:
		t.Fatal("the reader sent a second BODY")
	default:
	}
	if n := cache.puts.Load(); n != 1 {
		t.Fatalf("disk cache written %d times, want once", n)
	}
}

// holdReadAheadSlots takes every read-ahead slot the source has, so the next
// one granted is past the connection share; it returns the held releases.
func holdReadAheadSlots(t *testing.T, e *Engine) (*deliveryMeter, *[]func()) {
	m, _ := raMeters.Load(e)
	meter := m.(*deliveryMeter)
	held := new([]func())
	for range meter.owner.raQueueLimit() {
		r, err := meter.acquire(context.Background(), core.PriorityReadahead)
		if err != nil {
			t.Fatal(err)
		}
		*held = append(*held, r)
	}
	t.Cleanup(func() {
		for _, r := range *held {
			r()
		}
	})
	return meter, held
}

// A live copy alone publishes and is written; the hot buffer drops it during
// the write, and only then does a read-ahead copy ask for it, with every
// read-ahead slot taken. It takes the article being written at once, without
// waiting for a slot: no BODY, one write.
func TestLoneLiveCopyTakenWhileWritten(t *testing.T) {
	f, cache, e, rel, pf := tailFixture(t)
	holdReadAheadSlots(t, e)
	cache.writing, cache.written = make(chan struct{}, 2), make(chan struct{})
	written := sync.OnceFunc(func() { close(cache.written) })
	t.Cleanup(written)
	live := fetchLane(e, rel, pf, core.PriorityLive)
	waitLane(t, f.started, core.PriorityLive)
	f.open(core.PriorityLive)
	won := gotSeg(t, live, "live read")
	<-cache.writing
	e.hot.dropRelease(rel.digest)
	ahead := fetchLane(e, rel, pf, core.PriorityReadahead)
	if got := gotSeg(t, ahead, "read-ahead"); got.data == nil || !bytes.Equal(got.data, won.data) {
		t.Fatal("read-ahead was not given the article being written")
	}
	written()
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.started:
		t.Fatal("the read-ahead BODY was sent")
	default:
	}
	if n := cache.puts.Load(); n != 1 {
		t.Fatalf("disk cache written %d times, want once", n)
	}
}

// When the winner's disk write fails, a settled flight with durable
// prefetches joined writes the article itself, once: both prefetches then
// find it on disk and neither writes it again.
func TestSettledCopyWritesWhenWinnerWriteFails(t *testing.T) {
	f, cache, e, rel, pf := tailFixture(t)
	cache.failPut.Store(true)
	ahead := fetchLane(e, rel, pf, core.PriorityReadahead)
	waitLane(t, f.started, core.PriorityReadahead)
	global := pf.cacheSlot(0)
	pre := make(chan error, 2)
	var missing atomic.Int32
	for range 2 {
		go func() {
			seg, err := e.segment(context.Background(), rel, pf, 0, core.PriorityPrefetch, fetchOpts{cacheID: "rel", noHot: true})
			// As disk play-ahead does: write it if it is not on disk yet.
			if _, ok := cache.Get("rel", global); err == nil && !ok {
				err = cache.Put("rel", global, encodeSegment(seg))
				missing.Add(1)
			}
			pre <- err
		}()
	}
	waitFlightWaiters(t, e, rel, pf, core.PriorityReadahead, 3)
	live := fetchLane(e, rel, pf, core.PriorityLive)
	waitLane(t, f.started, core.PriorityLive)
	f.open(core.PriorityLive)
	gotSeg(t, live, "live read")
	gotSeg(t, ahead, "read-ahead")
	f.open(core.PriorityReadahead)
	for range 2 {
		select {
		case err := <-pre:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("prefetch did not finish")
		}
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if n := missing.Load(); n != 0 {
		t.Fatalf("%d prefetches found the article missing from disk", n)
	}
	if n := cache.puts.Load(); n != 2 {
		t.Fatalf("disk cache written %d times, want the failed write and one more", n)
	}
}

// A live read that found no read-ahead flight and paused before registering
// its own, while the read-ahead copy registered and was sent, joins that
// copy instead of sending a second BODY for the same article.
func TestLiveReadJoinsCopyRegisteredAfterItsCheck(t *testing.T) {
	f, cache, e, rel, pf := tailFixture(t)
	e.hedgeDelay = math.MaxInt64 // wait on the copy however slow it is
	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.testHook = func(at hookPoint, p core.Priority) {
		if at == hookAfterHedge {
			once.Do(func() {
				close(paused)
				<-resume
			})
		}
	}
	live := fetchLane(e, rel, pf, core.PriorityLive)
	<-paused
	ahead := fetchLane(e, rel, pf, core.PriorityReadahead)
	waitLane(t, f.started, core.PriorityReadahead)
	close(resume)
	f.open(core.PriorityReadahead)
	won := gotSeg(t, ahead, "read-ahead")
	if got := gotSeg(t, live, "live read"); got.data == nil || !bytes.Equal(got.data, won.data) {
		t.Fatal("the live read did not get the read-ahead copy")
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.started:
		t.Fatal("the live read sent its own BODY")
	default:
	}
	if n := cache.puts.Load(); n != 1 {
		t.Fatalf("disk cache written %d times, want once", n)
	}
}
