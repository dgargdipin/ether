package stream

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// prefixFetcher holds one article's body after reporting its first half
// through core.ArticleProgress, as a provider still sending would.
type prefixFetcher struct {
	*fakeFetcher
	gated      string
	sent       chan struct{} // closed once the gated body has started
	release    chan struct{} // closed to finish the gated body
	header     func(core.ArticlePart) core.ArticlePart
	final      []byte // returned instead of the posted bytes (another copy)
	first      []byte // returned by the gated article's first fetch only
	fail       error
	early      bool // fail fails at once, before any prefix is reported
	noCRC      bool // the article passes without a CRC that applies to it
	firstNoCRC bool // only the first copy lacks a CRC
	once       sync.Once
	// onProgress sees the priority of every fetch asked to report progress.
	onProgress func(core.Priority)
	// beforePrefix runs just before the gated prefix is reported.
	beforePrefix func()
	// cancelled is closed when the gated fetch ends by cancellation.
	cancelled chan struct{}
}

func newPrefixFetcher(gated string) *prefixFetcher {
	return &prefixFetcher{fakeFetcher: newFakeFetcher(), gated: gated, sent: make(chan struct{}), release: make(chan struct{}), cancelled: make(chan struct{})}
}

func (f *prefixFetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	return f.BodyPartProgress(ctx, id, groups, prio, nil)
}

func (f *prefixFetcher) BodyPartProgress(ctx context.Context, id string, groups []string, prio core.Priority, progress *core.ArticleProgress) ([]byte, core.ArticlePart, error) {
	if f.onProgress != nil && progress != nil && progress.Prefix != nil {
		f.mu.Lock()
		f.onProgress(prio)
		f.mu.Unlock()
	}
	if id != f.gated {
		return f.fakeFetcher.BodyPart(ctx, id, groups, prio)
	}
	f.mu.Lock()
	a := f.articles[id]
	f.bodyCalls[id]++
	first := f.bodyCalls[id] == 1
	f.mu.Unlock()
	if f.early {
		return nil, core.ArticlePart{}, f.fail
	}
	if progress != nil && progress.Prefix != nil {
		buf := make([]byte, len(a.data))
		half := copy(buf, a.data[:len(a.data)/2])
		part := a.part
		if f.header != nil {
			part = f.header(part)
		}
		if f.beforePrefix != nil {
			f.beforePrefix()
		}
		progress.Prefix(part, buf[:half])
	}
	f.once.Do(func() { close(f.sent) })
	select {
	case <-f.release:
	case <-ctx.Done():
		close(f.cancelled)
		return nil, core.ArticlePart{}, ctx.Err()
	}
	if f.fail != nil {
		return nil, core.ArticlePart{}, f.fail
	}
	data := a.data
	if f.final != nil {
		data = f.final
	}
	if f.first != nil && first {
		data = f.first
	}
	part := a.part
	part.CRCChecked = !f.noCRC && !(first && f.firstNoCRC)
	return bytes.Clone(data), part, nil
}

const prefixPart = 128 << 10

// openPrefixSource posts six parts and opens them; slot 2 is gated.
func openPrefixSource(t *testing.T, f *prefixFetcher) (*source, []byte) {
	t.Helper()
	data := randBytes(21, 6*prefixPart)
	f.gated = postID("movie.mkv", 3)
	doc := post(t, f.fakeFetcher, prefixPart, postFile{name: "movie.mkv", data: data})
	e := newTestEngine(t, f, nil, Options{})
	src := openSource(t, e, "prefix", doc).(*source)
	buf := make([]byte, 4096)
	if _, err := src.ReadMetadataAtContext(context.Background(), buf, 0); err != nil {
		t.Fatal(err)
	}
	if pf := src.plan.vols[0]; !pf.SizeKnown() {
		t.Fatal("file size not learned from the first article")
	}
	return src, data
}

func (s *source) startTestPrefix(ctx context.Context) *prefixFetch {
	return s.e.startPrefixFetch(ctx, s.rel, s.plan.vols[0], 2, s.fo)
}

func waitSent(t *testing.T, f *prefixFetcher) {
	t.Helper()
	select {
	case <-f.sent:
	case <-time.After(5 * time.Second):
		t.Fatal("gated body never started")
	}
}

// Proven bytes go out before the article completes; the hot buffer gets the
// article only once it is verified, and the handed-out bytes confirm.
func TestPrefixFetchHandsOutProvenBytesBeforeCompletion(t *testing.T) {
	f := newPrefixFetcher("")
	src, data := openPrefixSource(t, f)
	pf := src.plan.vols[0]
	fetch := src.startTestPrefix(context.Background())
	off := int64(2*prefixPart + 100)
	p := make([]byte, 256<<10)
	n, err := fetch.take(context.Background(), p, off)
	if err != nil || n != prefixPart/2-100 || !bytes.Equal(p[:n], data[off:off+int64(n)]) {
		t.Fatalf("take: %d bytes, %v", n, err)
	}
	key := segKey{src.rel.digest, pf.cacheSlot(2)}
	if _, ok := src.e.hot.get(key); ok {
		t.Fatal("unverified article entered the hot buffer")
	}
	close(f.release)
	if err := fetch.confirm(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := src.e.hot.get(key); !ok {
		t.Fatal("verified article not in the hot buffer")
	}
}

// A header that does not prove the slot's place publishes nothing: the read
// waits for the verified article as before.
func TestPrefixFetchRefusesUnprovenHeaders(t *testing.T) {
	for name, rewrite := range map[string]func(core.ArticlePart) core.ArticlePart{
		"part":      func(p core.ArticlePart) core.ArticlePart { p.Part++; return p },
		"offset":    func(p core.ArticlePart) core.ArticlePart { p.Begin += 512; p.End += 512; return p },
		"file size": func(p core.ArticlePart) core.ArticlePart { p.FileSize++; return p },
		"total":     func(p core.ArticlePart) core.ArticlePart { p.Total++; return p },
		"name":      func(p core.ArticlePart) core.ArticlePart { p.Name = "other.mkv"; return p },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPrefixFetcher("")
			f.header = rewrite
			src, _ := openPrefixSource(t, f)
			fetch := src.startTestPrefix(context.Background())
			got := make(chan int, 1)
			go func() {
				n, _ := fetch.take(context.Background(), make([]byte, 4096), 2*prefixPart)
				got <- n
			}()
			waitSent(t, f)
			select {
			case n := <-got:
				t.Fatalf("handed out %d unproven bytes", n)
			case <-time.After(150 * time.Millisecond):
			}
			close(f.release)
			if n := <-got; n != 0 {
				t.Fatalf("took %d bytes after completion, want the verified path", n)
			}
		})
	}
}

// Another copy is accepted only when it equals every byte handed out.
func TestPrefixFetchConfirmComparesHandedOutBytes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		flip    int // byte of the article changed in the final copy
		wantErr bool
	}{
		{"differs inside the sent span", 200, true},
		{"differs after the sent span", prefixPart - 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPrefixFetcher("")
			src, data := openPrefixSource(t, f)
			other := bytes.Clone(data[2*prefixPart : 3*prefixPart])
			other[tc.flip] ^= 0xff
			f.final = other
			fetch := src.startTestPrefix(context.Background())
			if n, err := fetch.take(context.Background(), make([]byte, 4096), 2*prefixPart); n != 4096 || err != nil {
				t.Fatalf("take %d %v", n, err)
			}
			close(f.release)
			err := fetch.confirm(context.Background())
			if tc.wantErr != (err != nil) || (err != nil && !errors.Is(err, ErrCorrupt)) {
				t.Fatalf("confirm: %v", err)
			}
		})
	}
}

// An article that fails after its prefix went out fails the confirmation.
func TestPrefixFetchConfirmFailsWhenArticleFails(t *testing.T) {
	f := newPrefixFetcher("")
	f.fail = core.ErrArticleCorrupt
	src, _ := openPrefixSource(t, f)
	fetch := src.startTestPrefix(context.Background())
	if n, err := fetch.take(context.Background(), make([]byte, 4096), 2*prefixPart); n == 0 || err != nil {
		t.Fatalf("take %d %v", n, err)
	}
	close(f.release)
	if err := fetch.confirm(context.Background()); !errors.Is(err, core.ErrArticleCorrupt) {
		t.Fatalf("confirm: %v", err)
	}
}

// Cancelling the read ends the wait and the fetch it started.
func TestPrefixFetchCancelEndsFetch(t *testing.T) {
	f := newPrefixFetcher("")
	f.header = func(p core.ArticlePart) core.ArticlePart { p.Part++; return p } // nothing to take
	src, _ := openPrefixSource(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	fetch := src.startTestPrefix(ctx)
	waitSent(t, f)
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	if _, err := fetch.take(ctx, make([]byte, 4096), 2*prefixPart); !errors.Is(err, context.Canceled) {
		t.Fatalf("take: %v", err)
	}
	select {
	case <-fetch.done:
	case <-time.After(2 * time.Second):
		t.Fatal("fetch kept running after its read was cancelled")
	}
}

func TestPrefixTakeRejectsReadyBytesAfterCancellation(t *testing.T) {
	f := &prefixFetch{prefix: &articlePrefix{data: []byte("prefix")}, done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if n, err := f.take(ctx, make([]byte, 6), 0); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("take after cancellation: %d, %v", n, err)
	}
}

func TestPrefixConfirmRequiresMatchingArticleExtent(t *testing.T) {
	f := newPrefixFetcher("")
	src, _ := openPrefixSource(t, f)
	fetch := src.startTestPrefix(context.Background())
	if n, err := fetch.take(context.Background(), make([]byte, 4096), 2*prefixPart); n != 4096 || err != nil {
		t.Fatalf("take: %d, %v", n, err)
	}
	close(f.release)
	<-fetch.done
	if _, err := fetch.confirmRest(context.Background()); err != nil {
		t.Fatal(err)
	}
	short := *fetch.seg
	short.data = short.data[:len(short.data)-1]
	fetch.seg = &short
	if _, err := fetch.confirmRest(context.Background()); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("confirm with a shorter article: %v", err)
	}
}

// Bytes handed out confirm only against an article whose trailer CRC
// applied and passed; one accepted without such a CRC fails the
// confirmation, though the article itself is still served as before.
func TestPrefixFetchConfirmNeedsCheckedCRC(t *testing.T) {
	f := newPrefixFetcher("")
	f.noCRC = true
	src, data := openPrefixSource(t, f)
	fetch := src.startTestPrefix(context.Background())
	off := int64(2 * prefixPart)
	p := make([]byte, 4096)
	if n, err := fetch.take(context.Background(), p, off); err != nil || n != len(p) {
		t.Fatalf("take: %d %v", n, err)
	}
	close(f.release)
	if err := fetch.confirm(context.Background()); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("confirm %v, want a corrupt-article error", err)
	}
	q := make([]byte, 4096)
	if _, err := src.ReadAt(q, off); err != nil || !bytes.Equal(q, data[off:off+4096]) {
		t.Fatalf("plain read: %v", err)
	}
}

// A prefix flight whose winning copy passed no CRC that applies to it
// neither teaches the file layout nor reaches the flight's waiters: the
// flight fetches the article again as an ordinary read, which serves them
// as it would with the setting off.
func TestPrefixFetchRefetchesUncheckedWinner(t *testing.T) {
	f := newPrefixFetcher("")
	f.firstNoCRC = true
	src, data := openPrefixSource(t, f)
	fetch := src.startTestPrefix(context.Background())
	if n, err := fetch.take(context.Background(), make([]byte, 4096), 2*prefixPart); n == 0 || err != nil {
		t.Fatalf("take %d %v", n, err)
	}
	close(f.release)
	<-fetch.done
	f.mu.Lock()
	calls := f.bodyCalls[f.gated]
	f.mu.Unlock()
	if calls != 2 {
		t.Fatalf("%d fetches of the article, want the unchecked copy and an ordinary one", calls)
	}
	if fetch.err != nil || !bytes.Equal(fetch.seg.data, data[2*prefixPart:3*prefixPart]) {
		t.Fatalf("fetch: %v", fetch.err)
	}
	if err := fetch.confirm(context.Background()); err != nil {
		t.Fatalf("confirm against the checked retry: %v", err)
	}
}

// Whether a copy passed its CRC is part of the normalized segment, so every
// path that normalizes an article (a retry after provider backoff too)
// keeps it.
func TestNormalizeKeepsCheckedCRC(t *testing.T) {
	f := newPrefixFetcher("")
	src, data := openPrefixSource(t, f)
	pf := src.plan.vols[0]
	part := core.ArticlePart{Name: "movie.mkv", FileSize: int64(len(data)), Part: 3, Total: 6, Begin: 2*prefixPart + 1, End: 3 * prefixPart}
	for _, checked := range []bool{false, true} {
		part.CRCChecked = checked
		seg, err := src.e.normalize(pf, 2, bytes.Clone(data[2*prefixPart:3*prefixPart]), part)
		if err != nil || seg.crcChecked != checked {
			t.Fatalf("normalize with CRCChecked %v: %v, crcChecked %v", checked, err, seg != nil && seg.crcChecked)
		}
	}
}

// A retry without an applicable CRC must also stay out of the cache and
// must not be handed to the prefix flight's waiters.
func TestPrefixFetchTwoUncheckedCopies(t *testing.T) {
	f := newPrefixFetcher("")
	f.noCRC = true
	cache := &memSegmentCache{}
	data := randBytes(21, 6*prefixPart)
	f.gated = postID("movie.mkv", 3)
	doc := post(t, f.fakeFetcher, prefixPart, postFile{name: "movie.mkv", data: data})
	e := newTestEngine(t, f, cache, Options{})
	src := openSource(t, e, "prefix", doc).(*source)
	if _, err := src.ReadMetadataAtContext(context.Background(), make([]byte, 4096), 0); err != nil {
		t.Fatal(err)
	}
	slot := data[2*prefixPart : 3*prefixPart]
	f.first = bytes.Clone(slot)
	f.first[prefixPart-1] ^= 0xff // after the early span: only the cache would show it
	pf := src.plan.vols[0]
	fetch := src.startTestPrefix(context.Background())
	if n, err := fetch.take(context.Background(), make([]byte, 4096), 2*prefixPart); n == 0 || err != nil {
		t.Fatalf("take %d %v", n, err)
	}
	key := segKey{src.rel.digest, pf.cacheSlot(2)}
	e.mu.Lock()
	stored := e.flights[flightKey{segKey: key, priority: core.PriorityLive}].stored
	e.mu.Unlock()
	close(f.release)
	if err := fetch.confirm(context.Background()); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("confirm %v, want a corrupt-article error", err)
	}
	if fetch.seg != nil || !errors.Is(fetch.err, ErrCorrupt) {
		t.Fatalf("waiters got segment %v with error %v", fetch.seg != nil, fetch.err)
	}
	<-stored
	if _, ok := src.e.hot.get(key); ok {
		t.Fatal("unchecked copy reached the hot buffer")
	}
	if _, ok := cache.Get(src.fo.cacheID, pf.cacheSlot(2)); ok {
		t.Fatal("unchecked copy reached the disk cache")
	}
}
