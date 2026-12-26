package stream

import (
	"bytes"
	"context"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/vault"
)

// sharedPart is the article size of these tests' postings: small, so the
// tests stay quick under the race detector, with as many articles as a
// real episode's opening.
const sharedPart = 64 << 10

// waitPersisted returns once no article is being fetched or written to disk.
// Each yield lets a pending write finish; nothing here measures time.
func waitPersisted(e *Engine) {
	for {
		e.mu.Lock()
		idle := len(e.flights) == 0 && e.persistBytes == 0 && len(e.persisting) == 0
		e.mu.Unlock()
		if idle {
			return
		}
		runtime.Gosched()
	}
}

// readRanges reads src start to end the way a player does: one byte range
// after another, through the context a playback session passes.
func readRanges(t *testing.T, ctx context.Context, src core.MediaSource, chunk int) []byte {
	t.Helper()
	reader, ok := src.(core.ContextReaderAt)
	if !ok {
		t.Fatalf("%T reads without a context", src)
	}
	out := make([]byte, 0, src.Size())
	buf := make([]byte, chunk)
	for off := int64(0); off < src.Size(); {
		n, err := reader.ReadAtContext(ctx, buf, off)
		out = append(out, buf[:n]...)
		off += int64(n)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read at %d: %v", off, err)
		}
	}
	return out
}

func playbackContext(t *testing.T, playID string) context.Context {
	return core.WithPlaybackRead(t.Context(), core.PlaybackRead{PlayID: playID})
}

// Two viewers of one episode, the second one well behind the first. The
// first plays the release one indexer listed, directly by byte range. The
// second was given the same posting from another indexer: another release ID
// and another NZB file (its files listed in a different order), opened the
// way a remux session opens a vaulted release. Every article must come from
// the providers once, and both viewers must get the exact file.
func TestStaggeredViewersOfOnePostingFetchEachArticleOnce(t *testing.T) {
	f := newFakeFetcher()
	episode := mkvBytes(11, 24*sharedPart)
	extras := randBytes(12, 5*sharedPart)
	video := postFile{name: "Show.S01E01.1080p.mkv", data: episode}
	nfo := postFile{name: "Show.S01E01.1080p.nfo", data: extras}
	first := post(t, f, sharedPart, video, nfo)
	second := post(t, f, sharedPart, nfo, video) // same articles, listed differently
	if bytes.Equal(first, second) {
		t.Fatal("the two listings must differ")
	}

	cache, err := segcache.Open(t.TempDir(), 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	e := sharedTestEngine(t, f, cache, Options{HotBufferBytes: 4 * sharedPart})

	// Viewer A: direct play of the first listing.
	a, err := e.Open(t.Context(), "indexer-one-release", first)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if got := readRanges(t, playbackContext(t, "fire-tv"), a, 4*sharedPart); !bytes.Equal(got, episode) {
		t.Fatal("viewer A got the wrong bytes")
	}
	waitPersisted(e)
	afterA := f.totalCalls()

	// Viewer B, still while A plays: the vault holds the first listing, and
	// the resolver's payload is the second listing.
	doc, err := nzb.Parse(first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.OpenRecordAlias(t.Context(), "indexer-two-release", "vault:posting", &vault.Record{NZB: doc}, second)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if got := readRanges(t, playbackContext(t, "roku"), b, sharedPart/8); !bytes.Equal(got, episode) {
		t.Fatal("viewer B got the wrong bytes")
	}
	waitPersisted(e)

	// Each article once: viewer A fetched the episode's, viewer B none.
	if want := (len(episode) + sharedPart - 1) / sharedPart; afterA != want {
		t.Fatalf("viewer A fetched %d articles, want the episode's %d once each", afterA, want)
	}
	if got := f.totalCalls() - afterA; got != 0 {
		t.Fatalf("viewer B fetched %d articles viewer A had already cached", got)
	}

	// What the dashboard reports per viewer: A's bytes came from the
	// providers, all of B's from the cache.
	fetched, cached := a.(core.SessionSourceReporter).SessionSourceBytes("fire-tv")
	if fetched != int64(len(episode)) || cached != 0 {
		t.Fatalf("viewer A: fetched %d, cached %d; want all %d fetched", fetched, cached, len(episode))
	}
	fetched, cached = b.(core.SessionSourceReporter).SessionSourceBytes("roku")
	if fetched != 0 || cached != int64(len(episode)) {
		t.Fatalf("viewer B: fetched %d, cached %d; want all %d from the cache", fetched, cached, len(episode))
	}
}

// The same listing played by two sessions shares one source (playback opens
// it once per release and NZB). The second viewer, behind the first, reads
// the first one's articles from the cache, and each session's counts are its
// own.
func TestStaggeredSessionsOfOneSourceFetchEachArticleOnce(t *testing.T) {
	f := newFakeFetcher()
	episode := mkvBytes(21, 24*sharedPart)
	doc := post(t, f, sharedPart, postFile{name: "Show.S01E02.1080p.mkv", data: episode})
	cache, err := segcache.Open(t.TempDir(), 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	e := sharedTestEngine(t, f, cache, Options{HotBufferBytes: 4 * sharedPart})
	src := openSource(t, e, "release", doc)

	if got := readRanges(t, playbackContext(t, "direct-play"), src, 4*sharedPart); !bytes.Equal(got, episode) {
		t.Fatal("first viewer got the wrong bytes")
	}
	waitPersisted(e)
	afterFirst := f.totalCalls()
	if got := readRanges(t, playbackContext(t, "remux"), src, sharedPart/8); !bytes.Equal(got, episode) {
		t.Fatal("second viewer got the wrong bytes")
	}
	waitPersisted(e)
	if got, want := f.totalCalls(), len(f.articles); afterFirst != want || got != want {
		t.Fatalf("providers were asked for %d articles (%d by the first viewer), want %d, none by the second", got, afterFirst, want)
	}
	reporter := src.(core.SessionSourceReporter)
	if fetched, cached := reporter.SessionSourceBytes("direct-play"); fetched != int64(len(episode)) || cached != 0 {
		t.Fatalf("first viewer: fetched %d, cached %d; want all %d fetched", fetched, cached, len(episode))
	}
	if fetched, cached := reporter.SessionSourceBytes("remux"); fetched != 0 || cached != int64(len(episode)) {
		t.Fatalf("second viewer: fetched %d, cached %d; want every byte from the cache", fetched, cached)
	}
}

// After a restart, another indexer's listing of a posting still reads what
// the first listing cached before it: the file homes are kept beside the
// cache and read on the first lookup. Homes of a release the cache evicted
// are dropped instead.
func TestAnotherListingReadsWhatWasCachedBeforeARestart(t *testing.T) {
	for _, evicted := range []bool{false, true} {
		name := "cached"
		if evicted {
			name = "evicted"
		}
		t.Run(name, func(t *testing.T) {
			f := newFakeFetcher()
			episode := mkvBytes(31, 24*sharedPart)
			video := postFile{name: "Show.S01E03.1080p.mkv", data: episode}
			nfo := postFile{name: "Show.S01E03.1080p.nfo", data: randBytes(32, 5*sharedPart)}
			first := post(t, f, sharedPart, video, nfo)
			second := post(t, f, sharedPart, nfo, video)
			dir, homes := t.TempDir(), t.TempDir()
			opts := Options{HotBufferBytes: 4 * sharedPart, FileHomesDir: homes}

			cache, err := segcache.Open(dir, 1<<30, nil)
			if err != nil {
				t.Fatal(err)
			}
			before := New(f, cache, opts, nil)
			before.hedgeDelay = math.MaxInt64
			a, err := before.Open(t.Context(), "indexer-one-release", first)
			if err != nil {
				t.Fatal(err)
			}
			if got := readRanges(t, playbackContext(t, "fire-tv"), a, 4*sharedPart); !bytes.Equal(got, episode) {
				t.Fatal("viewer A got the wrong bytes")
			}
			waitPersisted(before)
			_ = a.Close()
			_ = before.Close()
			if evicted {
				if err := cache.Remove("indexer-one-release"); err != nil {
					t.Fatal(err)
				}
			}
			_ = cache.Close()

			// Restart: a new cache and engine over the same directories.
			cache, err = segcache.Open(dir, 1<<30, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cache.Close() })
			if err := cache.Account(t.Context()); err != nil {
				t.Fatal(err)
			}
			after := sharedTestEngine(t, f, cache, opts)
			if after.homes.store.loaded {
				t.Fatal("file homes were read at startup")
			}
			doc, err := nzb.Parse(first)
			if err != nil {
				t.Fatal(err)
			}
			fetched := f.totalCalls()
			b, err := after.OpenRecordAlias(t.Context(), "indexer-two-release", "vault:posting", &vault.Record{NZB: doc}, second)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			if got := readRanges(t, playbackContext(t, "roku"), b, sharedPart/8); !bytes.Equal(got, episode) {
				t.Fatal("viewer B got the wrong bytes")
			}
			waitPersisted(after)
			fetched = f.totalCalls() - fetched
			if !evicted && fetched != 0 {
				t.Fatalf("viewer B fetched %d articles cached before the restart", fetched)
			}
			if evicted {
				if want := (len(episode) + sharedPart - 1) / sharedPart; fetched != want {
					t.Fatalf("viewer B fetched %d articles, want all %d: nothing was cached", fetched, want)
				}
				// A home of an evicted release is dropped when a lookup
				// misses it (and when the log is compacted).
				id, _ := b.(*source).plan.vols[0].identity()
				after.homes.mu.Lock()
				list, _ := after.homes.homes.Peek(id)
				after.homes.mu.Unlock()
				for _, home := range list {
					if home.cacheID == "indexer-one-release" {
						t.Fatal("kept a home of an evicted release")
					}
				}
			}
		})
	}
}

// gatedFetcher holds every fetch of one article until released, and reports
// each one that reaches the providers.
type gatedFetcher struct {
	*fakeFetcher
	id      string
	entered chan struct{}
	release chan struct{}
}

func (g *gatedFetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	if id == g.id {
		g.entered <- struct{}{}
		select {
		case <-g.release:
		case <-ctx.Done():
			return nil, core.ArticlePart{}, ctx.Err()
		}
	}
	return g.fakeFetcher.BodyPart(ctx, id, groups, prio)
}

// Two viewers of different listings of one posting read the same article at
// the same moment: one provider fetch serves both.
func TestSimultaneousViewersOfTwoListingsShareOneFetch(t *testing.T) {
	f := newFakeFetcher()
	const part = sharedPart
	episode := mkvBytes(41, 24*sharedPart)
	video := postFile{name: "Show.S01E04.1080p.mkv", data: episode}
	nfo := postFile{name: "Show.S01E04.1080p.nfo", data: randBytes(42, 5*sharedPart)}
	first := post(t, f, part, video, nfo)
	second := post(t, f, part, nfo, video)
	gated := &gatedFetcher{fakeFetcher: f, id: postID(video.name, 10), entered: make(chan struct{}, 2), release: make(chan struct{})}
	// No disk cache: only the shared flight can save the second fetch.
	e := sharedTestEngine(t, gated, nil, Options{})
	a := openSource(t, e, "indexer-one-release", first)
	b := openSource(t, e, "indexer-two-release", second)

	off := int64(9 * part) // part 10
	read := func(src core.MediaSource, playID string, out chan<- []byte) {
		buf := make([]byte, part)
		n, err := src.(core.MetadataReaderAt).ReadMetadataAtContext(playbackContext(t, playID), buf, off)
		if err != nil {
			t.Errorf("%s: read: %v", playID, err)
		}
		out <- buf[:n]
	}
	gotA, gotB := make(chan []byte, 1), make(chan []byte, 1)
	go read(a, "fire-tv", gotA)
	<-gated.entered // A's fetch is at the provider

	go read(b, "roku", gotB)
	// Wait until B has joined A's flight, or (without sharing) reached the
	// provider itself. Each yield lets B progress; nothing here measures time.
	for joined := false; !joined; {
		select {
		case <-gated.entered:
			joined = true
		default:
			e.mu.Lock()
			for _, list := range e.articleFlights {
				for _, af := range list {
					joined = joined || af.fl.waiters >= 2
				}
			}
			e.mu.Unlock()
			runtime.Gosched()
		}
	}
	close(gated.release)

	want := episode[off : off+part]
	if got := <-gotA; !bytes.Equal(got, want) {
		t.Fatal("viewer A got the wrong bytes")
	}
	if got := <-gotB; !bytes.Equal(got, want) {
		t.Fatal("viewer B got the wrong bytes")
	}
	if n := f.calls(gated.id); n != 1 {
		t.Fatalf("the shared article was fetched %d times, want once", n)
	}
	if e.sharedJoins.Load() != 1 {
		t.Fatalf("shared joins = %d, want 1", e.sharedJoins.Load())
	}
	if fetched, cached := b.(core.SessionSourceReporter).SessionSourceBytes("roku"); fetched != 0 || cached != part {
		t.Fatalf("viewer B: fetched %d, cached %d; want the shared article from the cache", fetched, cached)
	}
	if fetched, cached := a.(core.SessionSourceReporter).SessionSourceBytes("fire-tv"); fetched != part || cached != 0 {
		t.Fatalf("viewer A: fetched %d, cached %d; want the article fetched", fetched, cached)
	}
}

// sharedTestEngine is newTestEngine without the live hedge: a live read
// waits for a read-ahead flight already fetching its article however slow
// the machine is, so provider fetch counts are exact.
func sharedTestEngine(t testing.TB, f core.ArticleFetcher, cache core.SegmentCache, opts Options) *Engine {
	t.Helper()
	e := newTestEngine(t, f, cache, opts)
	e.hedgeDelay = math.MaxInt64
	return e
}

// A file home that names the wrong place (a stale or damaged entry) points
// file X at a same-sized file Y's cached articles. Every such hit must be a
// miss: X's reader gets X's bytes, fetched from the providers.
func TestWrongFileHomeIsAMissNotAnotherFilesBytes(t *testing.T) {
	f := newFakeFetcher()
	x := mkvBytes(61, 12*sharedPart)
	y := mkvBytes(62, 12*sharedPart)
	docX := post(t, f, sharedPart, postFile{name: "Movie.X.mkv", data: x})
	docY := post(t, f, sharedPart, postFile{name: "Movie.Y.mkv", data: y})
	cache, err := segcache.Open(t.TempDir(), 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	e := sharedTestEngine(t, f, cache, Options{HotBufferBytes: 4 * sharedPart})
	b := openSource(t, e, "Y", docY)
	if got := readRanges(t, playbackContext(t, "y"), b, 4*sharedPart); !bytes.Equal(got, y) {
		t.Fatal("Y read the wrong bytes")
	}
	waitPersisted(e)
	a := openSource(t, e, "X", docX)
	pfX := a.(*source).rel.files[0]
	pfY := b.(*source).rel.files[0]
	id, _ := pfX.identity()
	wrong := fileHome{cacheID: "Y", segBase: pfY.segBase}
	e.homes.mu.Lock()
	e.homes.homes.Add(id, []fileHome{wrong})
	e.homes.mu.Unlock()

	if got := readRanges(t, playbackContext(t, "x"), a, 4*sharedPart); !bytes.Equal(got, x) {
		t.Fatalf("X read bytes that are not file X (shared hits %d)", e.sharedHits.Load())
	}
	if n := e.sharedHits.Load(); n != 0 {
		t.Fatalf("%d hits from another file's articles", n)
	}
	e.homes.mu.Lock()
	list, _ := e.homes.homes.Peek(id)
	e.homes.mu.Unlock()
	if slices.Contains(list, wrong) {
		t.Fatal("the wrong home is still tried")
	}
}

// Two writers' lines spliced into one ("H1 12" + "34 \"relB\"") still look
// like a line. Its CRC rejects it, and after a restart over a log holding it
// the file reads its own bytes.
func TestSplicedFileHomeLineIsRejected(t *testing.T) {
	var x, y fileIdentity
	x[0], y[0] = 1, 2
	l1 := string(appendHomeLine(nil, storedHome{x, fileHome{cacheID: "relA", segBase: 12}}))
	l2 := string(appendHomeLine(nil, storedHome{y, fileHome{cacheID: "relB", segBase: 34}}))
	for _, line := range []string{l1, l2} {
		if _, ok := parseHomeLine(strings.TrimSuffix(line, "\n")); !ok {
			t.Fatalf("rejected a whole line %q", line)
		}
	}
	spliced := l1[:strings.Index(l1, " 12 ")+3] + l2[strings.Index(l2, " 34 ")+3:]
	if r, ok := parseHomeLine(strings.TrimSuffix(spliced, "\n")); ok {
		t.Fatalf("accepted the spliced line %q as %x → %+v", spliced, r.id[:1], r.home)
	}

	// End to end: a log line, CRC and all, naming file Y's place as file
	// X's home is still only a miss.
	f := newFakeFetcher()
	xData := mkvBytes(63, 12*sharedPart)
	yData := mkvBytes(64, 12*sharedPart)
	docX := post(t, f, sharedPart, postFile{name: "Movie.X.mkv", data: xData})
	docY := post(t, f, sharedPart, postFile{name: "Movie.Y.mkv", data: yData})
	dir, homes := t.TempDir(), t.TempDir()
	opts := Options{HotBufferBytes: 4 * sharedPart, FileHomesDir: homes}
	cache, err := segcache.Open(dir, 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	e := sharedTestEngine(t, f, cache, opts)
	b := openSource(t, e, "Y", docY)
	if got := readRanges(t, playbackContext(t, "y"), b, 4*sharedPart); !bytes.Equal(got, yData) {
		t.Fatal("Y read the wrong bytes")
	}
	waitPersisted(e)
	rel, err := e.acquire(docX, "X")
	if err != nil {
		t.Fatal(err)
	}
	xID, _ := rel.files[0].identity()
	e.release(rel)
	line := appendHomeLine(nil, storedHome{xID, fileHome{cacheID: "Y", segBase: b.(*source).rel.files[0].segBase}})
	if err := os.WriteFile(filepath.Join(homes, homeLogName), line, 0o600); err != nil {
		t.Fatal(err)
	}

	after := sharedTestEngine(t, f, cache, opts)
	a := openSource(t, after, "X", docX)
	if got := readRanges(t, playbackContext(t, "x"), a, 4*sharedPart); !bytes.Equal(got, xData) {
		t.Fatal("X read bytes that are not file X")
	}
	if n := after.sharedHits.Load(); n != 0 {
		t.Fatalf("%d hits from another file's articles", n)
	}
}

// readRangesN reads [0, limit) of src chunk by chunk, as a player does.
func readRangesN(t *testing.T, ctx context.Context, src core.MediaSource, chunk int, limit int64) []byte {
	t.Helper()
	r := src.(core.ContextReaderAt)
	out := make([]byte, 0, limit)
	buf := make([]byte, chunk)
	for off := int64(0); off < limit; {
		n, err := r.ReadAtContext(ctx, buf[:min(int64(chunk), limit-off)], off)
		out = append(out, buf[:n]...)
		off += int64(n)
		if err != nil {
			t.Fatalf("read at %d: %v", off, err)
		}
	}
	return out
}

// A first-ever play by one viewer: nothing was cached and nobody else
// watched, so none of it is "from cache", however far read-ahead got and
// although opening fetched the first article before any read. Reading the
// opening again (a prober, a restarted remux) adds nothing.
func TestColdPlayReportsNothingFromCache(t *testing.T) {
	f := newFakeFetcher()
	episode := mkvBytes(51, 24*sharedPart)
	doc := post(t, f, sharedPart, postFile{name: "Show.S02E01.1080p.mkv", data: episode})
	cache, err := segcache.Open(t.TempDir(), 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	e := sharedTestEngine(t, f, cache, Options{HotBufferBytes: 4 * sharedPart})
	src := openSource(t, e, "release", doc)
	if f.totalCalls() == 0 {
		t.Fatal("opening fetched nothing; the test needs an article fetched before playback")
	}
	ctx := playbackContext(t, "cold")
	const head = 8 * sharedPart
	if got := readRangesN(t, ctx, src, sharedPart/4, head); !bytes.Equal(got, episode[:head]) {
		t.Fatal("wrong bytes")
	}
	reporter := src.(core.SessionSourceReporter)
	fetched, cached := reporter.SessionSourceBytes("cold")
	if cached != 0 || fetched < head {
		t.Fatalf("cold play: fetched %d, cached %d; want at least %d fetched, none from the cache", fetched, cached, head)
	}
	readRangesN(t, ctx, src, sharedPart/4, head)
	if f2, c2 := reporter.SessionSourceBytes("cold"); f2 != fetched || c2 != 0 {
		t.Fatalf("re-reading the opening: fetched %d → %d, cached 0 → %d", fetched, f2, c2)
	}
}

// A node whose reads all hit its own cache never reads its homes log, so
// restarts keep appending the same homes. Past its limit the log is
// compacted in the background to what memory holds, without being read on
// a playback path.
func TestUnreadFileHomesLogIsCompacted(t *testing.T) {
	dir := t.TempDir()
	var id fileIdentity
	id[0] = 7
	home := fileHome{cacheID: "release", segBase: 0}
	line := appendHomeLine(nil, storedHome{id, home})
	if err := os.WriteFile(filepath.Join(dir, homeLogName), bytes.Repeat(line, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newFileHomes(dir, nil, nil)
	h.store.limit = int64(100 * len(line)) // as if maxUnloadedHomeLog were small
	h.homes.Add(id, []fileHome{home})
	h.store.append([]storedHome{{id, fileHome{cacheID: "other", segBase: 64}}}, h)
	h.store.wg.Wait() // the compaction (close would skip its rewrite)
	data, err := os.ReadFile(filepath.Join(dir, homeLogName))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("compacted log holds %d lines, want the 2 distinct homes:\n%s", len(lines), data)
	}
	for _, l := range lines {
		if _, ok := parseHomeLine(l); !ok {
			t.Fatalf("compacted log line %q does not parse", l)
		}
	}
}

// Viewer A's listing cached the episode. Warming the second listing of the
// same posting ahead of its viewer (play-ahead, startup warming) finds every
// article already on disk: it fetches nothing and writes nothing. A managed
// preload of the second listing still stores and pins its own copy, as its
// retention checks require.
func TestSecondListingCacheFillWritesNothingAlreadyCached(t *testing.T) {
	f := newFakeFetcher()
	episode := mkvBytes(71, 24*sharedPart)
	video := postFile{name: "Show.S03E01.1080p.mkv", data: episode}
	nfo := postFile{name: "Show.S03E01.1080p.nfo", data: randBytes(72, 2*sharedPart)}
	first := post(t, f, sharedPart, video, nfo)
	second := post(t, f, sharedPart, nfo, video)
	cache, err := segcache.Open(t.TempDir(), 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	e := sharedTestEngine(t, f, cache, Options{HotBufferBytes: 4 * sharedPart})
	a := openSource(t, e, "indexer-one-release", first)
	if got := readRanges(t, playbackContext(t, "a"), a, 4*sharedPart); !bytes.Equal(got, episode) {
		t.Fatal("A read the wrong bytes")
	}
	waitPersisted(e)
	before := f.totalCalls()

	if err := e.Prefetch(t.Context(), "indexer-two-release", second, 0, int64(len(episode))); err != nil {
		t.Fatal(err)
	}
	waitPersisted(e)
	if n := f.totalCalls() - before; n != 0 {
		t.Fatalf("warming the second listing fetched %d articles", n)
	}
	if n := cache.ReleaseBytes("indexer-two-release"); n != 0 {
		t.Fatalf("warming the second listing wrote %d bytes the first listing already holds", n)
	}

	if err := e.DurablePrefetch(t.Context(), "indexer-two-release", second, 0, int64(len(episode))); err != nil {
		t.Fatalf("managed preload of the second listing: %v", err)
	}
	if n := f.totalCalls() - before; n != 0 {
		t.Fatalf("the managed preload fetched %d articles", n)
	}
	if n := cache.ReleaseBytes("indexer-two-release"); n < int64(len(episode)) {
		t.Fatalf("the managed preload kept %d bytes of its own, want the whole episode", n)
	}
}

// A viewer's play-ahead stores the articles ahead of it on disk only. When
// the viewer reaches them they were still fetched for it, not "from cache";
// a second viewer of the same source reading them later gets them from the
// cache. Nothing is counted before it is read.
func TestPlayAheadOnDiskCountsAsFetchedForItsViewer(t *testing.T) {
	f := newFakeFetcher()
	episode := mkvBytes(81, 24*sharedPart)
	doc := post(t, f, sharedPart, postFile{name: "Show.S03E02.1080p.mkv", data: episode})
	cache, err := segcache.Open(t.TempDir(), 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	e := sharedTestEngine(t, f, cache, Options{HotBufferBytes: 4 * sharedPart})
	src := openSource(t, e, "release", doc).(*source)
	tally := src.sessions.of("viewer")
	err = e.prefetchRangeN(t.Context(), src.rel, src.plan, src.fo.cacheID, 0, src.Size(), rangeOpts{parallel: 4, tally: tally, drain: true})
	if err != nil {
		t.Fatal(err)
	}
	waitPersisted(e)
	if fetched, cached := src.SessionSourceBytes("viewer"); fetched != 0 || cached != 0 {
		t.Fatalf("before any read: fetched %d, cached %d; want nothing counted", fetched, cached)
	}
	if got := readRanges(t, playbackContext(t, "viewer"), src, sharedPart/2); !bytes.Equal(got, episode) {
		t.Fatal("the viewer read the wrong bytes")
	}
	if fetched, cached := src.SessionSourceBytes("viewer"); fetched != int64(len(episode)) || cached != 0 {
		t.Fatalf("viewer: fetched %d, cached %d; want all %d fetched for it", fetched, cached, len(episode))
	}
	if got := readRanges(t, playbackContext(t, "second"), src, sharedPart/2); !bytes.Equal(got, episode) {
		t.Fatal("the second viewer read the wrong bytes")
	}
	if fetched, cached := src.SessionSourceBytes("second"); fetched != 0 || cached != int64(len(episode)) {
		t.Fatalf("second viewer: fetched %d, cached %d; want all %d from the cache", fetched, cached, len(episode))
	}
}
