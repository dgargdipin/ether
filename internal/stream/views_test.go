package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/ramcache"
	"github.com/braedonsaunders/ether/internal/segcache"
)

var _ core.ViewReaderAt = (*source)(nil)

// viewTestSource posts a 3 MB video in 100 kB articles behind a hot buffer of
// two segments, a RAM cache of about six and a disk cache, so reads come from
// the network, from memory (hot buffer or RAM cache) and from the disk cache.
func viewTestSource(t *testing.T) (*Engine, *source, []byte) {
	t.Helper()
	return viewTestSourceWith(t, nil)
}

// viewTestSourceWith is viewTestSource with the disk cache seen through wrap.
func viewTestSourceWith(t *testing.T, wrap func(*segcache.Cache) core.SegmentCache) (*Engine, *source, []byte) {
	t.Helper()
	f := newFakeFetcher()
	data := mkvBytes(11, 3_000_000)
	doc := post(t, f, 100_000, postFile{name: "views.mkv", data: data})
	cache, err := segcache.Open(t.TempDir(), 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	mc := ramcache.New()
	mc.SetBudget(700_000)
	t.Cleanup(mc.Close)
	var disk core.SegmentCache = cache
	if wrap != nil {
		disk = wrap(cache)
	}
	e := newTestEngine(t, f, disk, Options{HotBufferBytes: 250_000, MemoryCache: mc})
	return e, openSource(t, e, "views", doc).(*source), data
}

// lendRead reads [off, off+n) through ReadViewsAtContext and checks the
// result against data: the right count, io.EOF exactly for a short read, views
// (never a copy) and an untouched buffer.
func lendRead(src *source, data []byte, off int64, n int) ([][]byte, error) {
	p := make([]byte, n)
	got, views, err := src.ReadViewsAtContext(context.Background(), p, off)
	end := min(off+int64(n), int64(len(data)))
	switch {
	case int64(got) != end-off || (err != nil && !errors.Is(err, io.EOF)) || errors.Is(err, io.EOF) != (end-off < int64(n)):
		return nil, fmt.Errorf("ReadViewsAtContext(%d, %d) = %d, %v; want %d", n, off, got, err, end-off)
	case views == nil:
		return nil, fmt.Errorf("ReadViewsAtContext(%d, %d) copied instead of lending", n, off)
	case !bytes.Equal(bytes.Join(views, nil), data[off:end]):
		return nil, fmt.Errorf("ReadViewsAtContext(%d, %d) lent wrong bytes", n, off)
	case !allZero(p):
		return nil, fmt.Errorf("ReadViewsAtContext(%d, %d) wrote the buffer", n, off)
	}
	return views, nil
}

func readViews(t testing.TB, src *source, data []byte, off int64, n int) [][]byte {
	t.Helper()
	views, err := lendRead(src, data, off, n)
	if err != nil {
		t.Fatal(err)
	}
	return views
}

func allZero(p []byte) bool { return bytes.Count(p, []byte{0}) == len(p) }

// Views hold exactly the bytes a copying read returns: inside a segment,
// across segment boundaries, at the end of the file, from every tier.
func TestViewsMatchCopiedReads(t *testing.T) {
	e, src, data := viewTestSource(t)
	r := rand.New(rand.NewPCG(5, 9))
	var fetched, memory int64
	for range 300 {
		off := r.Int64N(int64(len(data)))
		n := 1 + r.IntN(1<<20)
		before := e.Stats()
		readViews(t, src, data, off, n)
		after := e.Stats()
		fetched += after.Fetches - before.Fetches
		memory += after.HotHits - before.HotHits
		want := make([]byte, n)
		got, err := src.ReadAtContext(context.Background(), want, off)
		if (err != nil && !errors.Is(err, io.EOF)) || !bytes.Equal(want[:got], data[off:off+int64(got)]) {
			t.Fatalf("copying read at %d: %v", off, err)
		}
	}
	// An article can still serve readers from memory while its disk write
	// runs, even after both caches have dropped it. Join the writes and
	// clear those caches before checking that the short tail read uses disk.
	tail := int64(len(data)) - 5
	readViews(t, src, data, tail, 1<<20)
	waitPersisted(e)
	e.hot.evict(nil, nil)
	e.hot.extended.Clear()
	before := e.Stats()
	readViews(t, src, data, tail, 1<<20)
	disk := e.Stats().CacheHits - before.CacheHits
	if fetched == 0 || memory == 0 || disk == 0 {
		t.Fatalf("lent reads did not reach every tier: fetched %d, from memory %d, from disk %d", fetched, memory, disk)
	}
	t.Logf("lent segments: fetched %d, from memory %d, from disk %d", fetched, memory, disk)
}

// heldSegment reports whether v points into the bytes of a decoded segment
// memory holds now for readers: the hot buffer, the RAM cache, or the
// articles kept while their disk write runs.
func heldSegment(e *Engine, rel string, v []byte) bool {
	within := func(seg *segData) bool {
		return seg != nil && overlaps(v, seg.data)
	}
	for i := range 64 {
		if seg, ok := e.hot.get(segKey{rel, i}); ok && within(seg) {
			return true
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for k, p := range e.persisting {
		if k.rel == rel && within(p.seg) {
			return true
		}
	}
	return false
}

func overlaps(a, b []byte) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	pa, pb := uintptr(unsafe.Pointer(unsafe.SliceData(a))), uintptr(unsafe.Pointer(unsafe.SliceData(b)))
	return pa < pb+uintptr(len(b)) && pb < pa+uintptr(len(a))
}

// A view outlives its segment's place in memory unchanged: after the hot
// buffer and the RAM cache have evicted it and its disk write has ended (an
// article being written is kept for readers until then), garbage has been
// collected, segment-sized buffers have been allocated and filled, and the
// same segments have been read again into new memory.
func TestViewsSurviveEviction(t *testing.T) {
	e, src, data := viewTestSource(t)
	type held struct {
		off   int64
		views [][]byte
	}
	var kept []held
	for _, off := range []int64{0, 250_000, 1_000_000, 2_950_000} {
		views := readViews(t, src, data, off, 300_000)
		// Before eviction the views are the cached segments themselves,
		// not copies of them.
		aliased := false
		for _, v := range views {
			aliased = aliased || heldSegment(e, src.rel.digest, v)
		}
		if !aliased {
			t.Fatalf("no view of the read at %d points into a cached segment", off)
		}
		kept = append(kept, held{off, views})
	}
	// Evict: read the rest of the file through a small hot buffer and RAM
	// cache, let every article reach the disk (until then readers take the
	// article being written), then trim the hot buffer as if memory pressure
	// took its budget to zero and clear shared RAM.
	readViews(t, src, data, 0, len(data))
	waitPersisted(e)
	e.hot.mu.Lock()
	e.hot.trimLocked(0)
	e.hot.mu.Unlock()
	e.hot.extended.Clear()
	for _, h := range kept {
		for _, v := range h.views {
			if heldSegment(e, src.rel.digest, v) {
				t.Fatal("a viewed segment is still cached; the test did not evict it")
			}
		}
	}
	var junk [][]byte
	for range 3 {
		runtime.GC()
		for range 40 {
			junk = append(junk, bytes.Repeat([]byte{0xa5}, 100_000))
		}
	}
	// The same segments again, from the disk cache: new memory, never the
	// memory the held views keep alive.
	again := readViews(t, src, data, 0, len(data))
	for _, h := range kept {
		for _, v := range h.views {
			for _, w := range again {
				if overlaps(v, w) {
					t.Fatal("a re-read lent memory a held view still uses")
				}
			}
		}
	}
	for _, h := range kept {
		end := min(h.off+300_000, int64(len(data)))
		if !bytes.Equal(bytes.Join(h.views, nil), data[h.off:end]) {
			t.Fatalf("views at %d changed after eviction", h.off)
		}
	}
	runtime.KeepAlive(junk)
}

// gatedWrites holds every disk write of the segment cache until open is
// closed, so articles stay in the window where readers take them while they
// are written.
type gatedWrites struct {
	*segcache.Cache
	open chan struct{}
}

func (c *gatedWrites) Put(id string, seg int, b []byte) error {
	<-c.open
	return c.Cache.Put(id, seg, b)
}

func (c *gatedWrites) PutParts(id string, seg int, head, data []byte) error {
	<-c.open
	return c.Cache.PutParts(id, seg, head, data)
}

// placedView is a lent view and the file offset of its first byte.
type placedView struct {
	b   []byte
	off int64
}

func placeViews(views [][]byte, off int64) []placedView {
	out := make([]placedView, 0, len(views))
	for _, v := range views {
		out = append(out, placedView{v, off})
		off += int64(len(v))
	}
	return out
}

// sameArticle reports whether overlapping views v and w are the same bytes
// of the file at the same place in memory: one immutable article lent twice.
// Memory that holds any other bytes of the file under a held view is
// aliasing.
func sameArticle(v, w placedView) bool {
	pv, pw := int64(uintptr(unsafe.Pointer(unsafe.SliceData(v.b)))), int64(uintptr(unsafe.Pointer(unsafe.SliceData(w.b))))
	return pv-pw == v.off-w.off
}

// A view held across eviction and re-reads never changes, wherever the
// re-read is served from. Read while the articles' disk writes are held, a
// re-read after the hot buffer and the RAM cache dropped them takes the
// article being written: the very bytes the view holds, never other memory.
// Once the writes end and memory is evicted again, a re-read comes from the
// disk into new memory, never memory a held view uses.
func TestHeldViewNeverAliasedAcrossEvictionAndReread(t *testing.T) {
	var gate *gatedWrites
	e, src, data := viewTestSourceWith(t, func(c *segcache.Cache) core.SegmentCache {
		gate = &gatedWrites{Cache: c, open: make(chan struct{})}
		return gate
	})
	release := sync.OnceFunc(func() { close(gate.open) })
	t.Cleanup(release) // before the engine's close, which joins the writes
	const off, n = 150_000, 800_000
	held := placeViews(readViews(t, src, data, off, n), off)
	want := bytes.Clone(data[off : off+n])
	unchanged := func(step string) {
		t.Helper()
		got := make([]byte, 0, n)
		for _, v := range held {
			got = append(got, v.b...)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("held views changed %s", step)
		}
	}
	evict := func() {
		e.hot.mu.Lock()
		e.hot.trimLocked(0)
		e.hot.mu.Unlock()
		e.hot.extended.Clear()
	}
	var junk [][]byte
	churn := func() {
		for range 3 {
			runtime.GC()
			for range 40 {
				junk = append(junk, bytes.Repeat([]byte{0x5a}, 100_000))
			}
		}
	}

	// Evict while every article is still being written.
	evict()
	churn()
	unchanged("after eviction")
	inWrite := 0
	for _, v := range held {
		if heldSegment(e, src.rel.digest, v.b) {
			inWrite++
		}
	}
	if inWrite == 0 {
		t.Fatal("no held view is of an article being written; the test does not reach that window")
	}
	again := placeViews(readViews(t, src, data, off, n), off)
	shared := 0
	for _, v := range held {
		for _, w := range again {
			if !overlaps(v.b, w.b) {
				continue
			}
			if !sameArticle(v, w) {
				t.Fatalf("a re-read lent memory under a held view (file offset %d) as file offset %d", v.off, w.off)
			}
			shared++
		}
	}
	if shared == 0 {
		t.Fatal("no re-read took an article being written; the test does not reach that window")
	}
	unchanged("after a re-read of articles being written")

	// Let the writes end, evict again, and read from the disk.
	release()
	waitPersisted(e)
	evict()
	churn()
	for _, v := range held {
		if heldSegment(e, src.rel.digest, v.b) {
			t.Fatal("a viewed article is still held in memory; the test did not evict it")
		}
	}
	fromDisk := placeViews(readViews(t, src, data, off, n), off)
	for _, v := range held {
		for _, w := range fromDisk {
			if overlaps(v.b, w.b) {
				t.Fatalf("a re-read from the disk lent memory a held view still uses (file offset %d)", v.off)
			}
		}
	}
	unchanged("after a re-read from the disk")
	runtime.KeepAlive(junk)
}

// Under -race: readers keep checking views they hold while others fetch,
// evict and re-read the same segments. A write to viewed memory is a race
// the detector reports; reuse of it shows as changed bytes.
func TestViewsStableUnderConcurrentEviction(t *testing.T) {
	e, src, data := viewTestSource(t)
	var churn, lend sync.WaitGroup
	var stop atomic.Bool
	for w := range 4 {
		churn.Go(func() {
			r := rand.New(rand.NewPCG(uint64(w), 1))
			buf := make([]byte, 200_000)
			for !stop.Load() {
				off := r.Int64N(int64(len(data)))
				if _, err := src.ReadAtContext(context.Background(), buf, off); err != nil && !errors.Is(err, io.EOF) {
					t.Error(err)
					return
				}
				if r.IntN(8) == 0 {
					e.hot.dropRelease(src.rel.digest)
				}
			}
		})
	}
	for w := range 4 {
		lend.Go(func() {
			r := rand.New(rand.NewPCG(uint64(w), 2))
			for range 60 {
				off := r.Int64N(int64(len(data)))
				views, err := lendRead(src, data, off, 1+r.IntN(400_000))
				if err != nil {
					t.Error(err)
					return
				}
				runtime.Gosched()
				end := off + int64(len(bytes.Join(views, nil)))
				if !bytes.Equal(bytes.Join(views, nil), data[off:end]) {
					t.Errorf("views at %d changed while held", off)
					return
				}
			}
		})
	}
	lend.Wait()
	stop.Store(true)
	churn.Wait()
}

// Concealed gaps are lent as zeros, exactly as a copying read clears them.
func TestViewsConcealDamagedRanges(t *testing.T) {
	f := newFakeFetcher()
	data := damageMKV(0x80, false, false)
	doc := post(t, f, 32<<10, postFile{name: "video.mkv", data: data})
	f.setMissing(postID("video.mkv", 4)) // [96KiB,128KiB)
	e := newTestEngine(t, f, nil, Options{ReadAheadParallel: 1})
	src := openSource(t, e, "damage-views", doc).(*source)
	src.SetDamageHandler(func(off, n int64) bool { return n != 0 })
	want := bytes.Clone(data)
	clear(want[96<<10 : 128<<10])
	p := make([]byte, len(data))
	n, views, err := src.ReadViewsAtContext(context.Background(), p, 0)
	if err != nil || n != len(data) || views == nil || !bytes.Equal(bytes.Join(views, nil), want) {
		t.Fatalf("lent damaged read n=%d err=%v views=%v matches=%v", n, err, views != nil, bytes.Equal(bytes.Join(views, nil), want))
	}
	// Again with the gap known before the read.
	q := make([]byte, len(data)-64<<10)
	n, views, err = src.ReadViewsAtContext(context.Background(), q, 64<<10)
	if err != nil || n != len(q) || views == nil || !bytes.Equal(bytes.Join(views, nil), want[64<<10:]) {
		t.Fatalf("lent read over a known gap: n=%d err=%v", n, err)
	}
	if !allZero(p) || !allZero(q) {
		t.Fatal("a lending read wrote the buffer")
	}
}

// zero replaces lent bytes with zeros without writing the lent memory.
func TestViewSinkZero(t *testing.T) {
	a, b, c := []byte("aaaa"), []byte("bbbb"), []byte("cccc")
	var v viewSink
	v.add(a)
	v.add(b)
	v.add(c)
	v.zero(2, 9)
	if got := bytes.Join(v.views, nil); !bytes.Equal(got, []byte("aa\x00\x00\x00\x00\x00\x00\x00ccc")) || v.n != 12 {
		t.Fatalf("zero(2, 9) = %q (n=%d)", got, v.n)
	}
	if string(a)+string(b)+string(c) != "aaaabbbbcccc" {
		t.Fatal("zero wrote lent memory")
	}
	v.zeros(3)
	if v.n != 15 || len(bytes.Join(v.views, nil)) != 15 {
		t.Fatal("zeros miscounted")
	}
}

// Plans that assemble their bytes in the buffer (here an encrypted member)
// are read by copying: no views, the bytes in p. A layer that is reached
// with a sink anyway spoils it instead of lending.
func TestViewsFallBackToCopyingForEncryptedMembers(t *testing.T) {
	packed := readFixture(t, "7z-crypto/content.7z")
	want := readFixture(t, "7z-crypto/video.mkv")
	f := newFakeFetcher()
	doc := passwordNZB(postVolumes(t, f, 1009, [][]byte{packed}, func(int) string { return "video.7z.001" }), "Secret")
	e := newTestEngine(t, f, nil, Options{ReadAheadMin: 1, ReadAheadMax: 1})
	src := openSource(t, e, "views-encrypted", doc).(*source)
	if src.lendsViews() {
		t.Fatal("an encrypted member must not lend views")
	}
	p := make([]byte, 4000)
	n, views, err := src.ReadViewsAtContext(context.Background(), p, 100)
	if err != nil || n != len(p) || views != nil || !bytes.Equal(p, want[100:100+len(p)]) {
		t.Fatalf("ReadViewsAtContext = %d, views %v, %v; want the bytes copied into p", n, views != nil, err)
	}
	sink := &viewSink{}
	clear(p)
	n, err = src.readAtOpts(context.Background(), p, 100, false, 0, core.PriorityLive, nil, sink)
	if err != nil || n != len(p) || !sink.spoiled || len(sink.views) != 0 || !bytes.Equal(p, want[100:100+len(p)]) {
		t.Fatalf("read with a sink: n=%d err=%v spoiled=%v views=%d", n, err, sink.spoiled, len(sink.views))
	}
}

// A probe source reads on its own lane and copies; it never lends views.
func TestProbeSourceDoesNotLendViews(t *testing.T) {
	_, src, data := viewTestSource(t)
	ps := &probeSource{source: src, ctx: context.Background()}
	var _ core.ViewReaderAt = ps
	p := make([]byte, 300_000)
	n, views, err := ps.ReadViewsAtContext(context.Background(), p, 50_000)
	if err != nil || n != len(p) || views != nil || !bytes.Equal(p, data[50_000:350_000]) {
		t.Fatalf("probe ReadViewsAtContext = %d, views %v, %v; want the bytes copied into p", n, views != nil, err)
	}
}

// Spoiling a sink materializes any views already collected (including zeros)
// into dst so the read can finish copying without restarting.
func TestViewSinkSpoilMaterializesPriorViews(t *testing.T) {
	dst := bytes.Repeat([]byte{0x5a}, 11)
	v := viewSink{dst: dst}
	a, b := []byte("aaaa"), []byte("bbbb")
	v.add(a)
	v.zeros(3)
	v.add(b)
	v.spoil()
	if !v.spoiled || v.views != nil {
		t.Fatalf("after spoil: spoiled=%v views=%d", v.spoiled, len(v.views))
	}
	if !bytes.Equal(dst, []byte("aaaa\x00\x00\x00bbbb")) {
		t.Fatalf("materialized dst = %q", dst)
	}
}

type oversizedViewFetcher struct {
	*fakeFetcher
	id string
}

func (f oversizedViewFetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	data, part, err := f.fakeFetcher.BodyPart(ctx, id, groups, prio)
	if err == nil && id == f.id {
		buf := make([]byte, len(data), maxLentSegmentBytes+1)
		copy(buf, data)
		data = buf
	}
	return data, part, err
}

// A repaired span or an oversized backing array is copied into p instead of
// being lent as a view, even when earlier segments of the same read already
// lent into the sink and p starts with stale bytes from a buffer pool.
func TestViewsCopyRepairedSpansAndOversizedSegments(t *testing.T) {
	for _, tc := range []struct {
		name      string
		oversized bool
	}{
		{name: "repairedSpan"},
		{name: "oversizedCap", oversized: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeFetcher()
			data := mkvBytes(19, 300_000)
			doc := post(t, f, 100_000, postFile{name: "views.mkv", data: data})
			var fetcher core.ArticleFetcher = f
			if tc.oversized {
				fetcher = oversizedViewFetcher{fakeFetcher: f, id: postID("views.mkv", 2)}
			}
			e := newTestEngine(t, fetcher, nil, Options{HotBufferBytes: maxLentSegmentBytes, ReadAheadMin: 1, ReadAheadMax: 1})
			src := openSource(t, e, "views-cap-"+tc.name, doc).(*source)
			pf := src.plan.vols[0]
			// Warm only slot 0 so it is lent first and slot 1 remains
			// available for the repaired span or oversized fetch.
			if _, err := src.ReadMetadataAtContext(context.Background(), make([]byte, 16), 0); err != nil {
				t.Fatal(err)
			}
			key := segKey{src.rel.digest, pf.cacheSlot(1)}
			if !tc.oversized {
				e.hot.put(key, &segData{
					data:         bytes.Clone(data[100_000:200_000]),
					begin:        100_000,
					fileSize:     300_000,
					total:        3,
					name:         "views.mkv",
					repairedSpan: true,
				})
			}
			// Dirty buffer (as returned by playback's sync.Pool) spanning slots 0, 1 and 2.
			p := bytes.Repeat([]byte{0x5a}, 200_000)
			n, views, err := src.ReadViewsAtContext(context.Background(), p, 50_000)
			if err != nil || n != len(p) || views != nil || !bytes.Equal(p, data[50_000:250_000]) {
				t.Fatalf("ReadViewsAtContext = n=%d views=%v err=%v matches=%v", n, views != nil, err, bytes.Equal(p, data[50_000:250_000]))
			}
			if tc.oversized && e.hot.has(key) {
				t.Fatal("oversized fetch was retained in the hot buffer")
			}
		})
	}
}
