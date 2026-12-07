package stream

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type provisionalRead struct {
	n       int
	confirm func(context.Context) ([]byte, error)
	err     error
}

func openGatedSource(t *testing.T, opts Options) (*prefixFetcher, *source, []byte) {
	t.Helper()
	f := newPrefixFetcher("")
	data := randBytes(22, 6*prefixPart)
	f.gated = postID("movie.mkv", 3)
	doc := post(t, f.fakeFetcher, prefixPart, postFile{name: "movie.mkv", data: data})
	e := newTestEngine(t, f, nil, opts)
	src := openSource(t, e, "prefix-read", doc).(*source)
	if _, err := src.ReadMetadataAtContext(context.Background(), make([]byte, 4096), 0); err != nil {
		t.Fatal(err)
	}
	return f, src, data
}

func readProvisional(src *source, p []byte, off int64) chan provisionalRead {
	out := make(chan provisionalRead, 1)
	go func() {
		n, confirm, err := src.ReadAtProvisional(context.Background(), p, off)
		out <- provisionalRead{n, confirm, err}
	}()
	return out
}

// Off by default: the read waits for the verified article and needs no
// confirmation.
func TestReadAtProvisionalOffByDefault(t *testing.T) {
	f, src, data := openGatedSource(t, Options{})
	off := int64(2 * prefixPart)
	p := make([]byte, 64<<10)
	got := readProvisional(src, p, off)
	waitSent(t, f)
	select {
	case r := <-got:
		t.Fatalf("returned %d bytes before the article completed", r.n)
	case <-time.After(150 * time.Millisecond):
	}
	close(f.release)
	r := <-got
	if r.err != nil || r.n != len(p) || r.confirm != nil || !bytes.Equal(p, data[off:off+int64(len(p))]) {
		t.Fatalf("read %d %v, confirm %v", r.n, r.err, r.confirm != nil)
	}
}

// On: the head article's proven prefix comes back early with a
// confirmation, while a strict ReadAt of the same bytes still waits.
func TestReadAtProvisionalServesProvenPrefixWhenOn(t *testing.T) {
	f, src, data := openGatedSource(t, Options{ArticlePrefix: true})
	off := int64(2*prefixPart + 512)
	strict := make(chan error, 1)
	p := make([]byte, 256<<10)
	r := <-readProvisional(src, p, off)
	if r.err != nil || r.confirm == nil || r.n != prefixPart/2-512 || !bytes.Equal(p[:r.n], data[off:off+int64(r.n)]) {
		t.Fatalf("early read %d %v, confirm %v", r.n, r.err, r.confirm != nil)
	}
	go func() {
		q := make([]byte, 4096)
		_, err := src.ReadAt(q, off)
		if err == nil && !bytes.Equal(q, data[off:off+4096]) {
			err = ErrCorrupt
		}
		strict <- err
	}()
	select {
	case err := <-strict:
		t.Fatalf("strict ReadAt returned before the article completed: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(f.release)
	rest, err := r.confirm(context.Background())
	if err != nil || !bytes.Equal(rest, data[off+int64(r.n):3*prefixPart]) {
		t.Fatalf("confirm %v, %d bytes of the article after the early ones", err, len(rest))
	}
	if err := <-strict; err != nil {
		t.Fatal(err)
	}
	if c := f.calls(f.gated); c != 1 {
		t.Fatalf("gated article fetched %d times", c)
	}
}

// The setting follows the configuration and applies to a running engine.
func TestArticlePrefixSetting(t *testing.T) {
	var cfg config.Config
	if OptionsFromConfig(cfg).ArticlePrefix {
		t.Fatal("on by default")
	}
	cfg.Usenet.ServeArticlePrefix = true
	if !OptionsFromConfig(cfg).ArticlePrefix {
		t.Fatal("setting not passed to the engine")
	}
	f, src, _ := openGatedSource(t, Options{})
	src.e.UpdateArticlePrefix(true)
	r := <-readProvisional(src, make([]byte, 4096), 2*prefixPart)
	if r.err != nil || r.confirm == nil || r.n != 4096 {
		t.Fatalf("after turning it on: %d %v, confirm %v", r.n, r.err, r.confirm != nil)
	}
	close(f.release)
	if _, err := r.confirm(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Read-ahead never carries a progress report, even with the setting on.
func TestArticlePrefixNeverForReadAhead(t *testing.T) {
	f := newPrefixFetcher("")
	f.gated = "none"
	var speculative []core.Priority
	live := 0
	f.onProgress = func(prio core.Priority) {
		if prio != core.PriorityLive {
			speculative = append(speculative, prio)
		} else {
			live++
		}
	}
	data := randBytes(23, 24*prefixPart)
	doc := post(t, f.fakeFetcher, prefixPart, postFile{name: "movie.mkv", data: data})
	e := newTestEngine(t, f, nil, Options{ArticlePrefix: true})
	src := openSource(t, e, "prefix-ra", doc).(*source)
	if _, err := src.ReadMetadataAtContext(context.Background(), make([]byte, 4096), 0); err != nil {
		t.Fatal(err)
	}
	p := make([]byte, 64<<10)
	// A seek first, then a sequential read that read-ahead keeps ahead of.
	for _, off := range append([]int64{20 * prefixPart}, seqOffsets(int64(len(data)), int64(len(p)))...) {
		n, confirm, err := src.ReadAtProvisional(context.Background(), p, off)
		if err != nil || n == 0 || !bytes.Equal(p[:n], data[off:off+int64(n)]) {
			t.Fatalf("read at %d: %d %v", off, n, err)
		}
		if confirm != nil {
			if _, err := confirm(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(speculative) != 0 || live == 0 {
		t.Fatalf("progress asked at priorities %v, %d live", speculative, live)
	}
}

func seqOffsets(size, step int64) []int64 {
	var out []int64
	for off := int64(0); off < size; off += step {
		out = append(out, off)
	}
	return out
}

// Only a plain single-file layout serves early: a byte-split volume, like
// an archive member, waits for the checked article.
func TestReadAtProvisionalOnlyForPlainFiles(t *testing.T) {
	f := newPrefixFetcher("")
	data := randBytes(24, 6*prefixPart)
	vol := 3 * prefixPart
	f.gated = postID("movie.mkv.002", 2)
	doc := post(t, f.fakeFetcher, prefixPart,
		postFile{name: "movie.mkv.001", data: data[:vol]},
		postFile{name: "movie.mkv.002", data: data[vol:]},
	)
	e := newTestEngine(t, f, nil, Options{ArticlePrefix: true})
	src := openSource(t, e, "prefix-split", doc).(*source)
	if _, err := src.ReadMetadataAtContext(context.Background(), make([]byte, 4096), 0); err != nil {
		t.Fatal(err)
	}
	// Verify the second volume's place before the gated read.
	if _, err := src.ReadAt(make([]byte, 4096), int64(vol)); err != nil {
		t.Fatal(err)
	}
	off := int64(vol + prefixPart)
	p := make([]byte, 4096)
	got := readProvisional(src, p, off)
	waitSent(t, f)
	select {
	case r := <-got:
		t.Fatalf("split volume returned %d bytes before the article completed", r.n)
	case <-time.After(150 * time.Millisecond):
	}
	close(f.release)
	if r := <-got; r.err != nil || r.confirm != nil || !bytes.Equal(p, data[off:off+4096]) {
		t.Fatalf("read %d %v, confirm %v", r.n, r.err, r.confirm != nil)
	}
}

// Damage recorded while the prefix was on its way withdraws it: the read
// waits for the article as before.
func TestReadAtProvisionalRechecksDamageAtHandoff(t *testing.T) {
	f, src, data := openGatedSource(t, Options{ArticlePrefix: true})
	f.beforePrefix = func() {
		src.damage.mu.Lock()
		src.damage.spans = append(src.damage.spans, damageSpan{5 * prefixPart, 5*prefixPart + 10})
		src.damage.mu.Unlock()
	}
	off := int64(2 * prefixPart)
	p := make([]byte, 4096)
	got := readProvisional(src, p, off)
	waitSent(t, f)
	select {
	case r := <-got:
		t.Fatalf("returned %d bytes after damage was recorded", r.n)
	case <-time.After(150 * time.Millisecond):
	}
	close(f.release)
	if r := <-got; r.err != nil || r.confirm != nil || !bytes.Equal(p, data[off:off+4096]) {
		t.Fatalf("read %d %v, confirm %v", r.n, r.err, r.confirm != nil)
	}
}

// A client that leaves after the early bytes releases the head fetch and its
// confirmation: read-ahead does not keep the article's fetch alive.
func TestReadAtProvisionalDisconnectReleasesHeadFetch(t *testing.T) {
	f, src, _ := openGatedSource(t, Options{ArticlePrefix: true})
	ctx, cancel := context.WithCancel(context.Background())
	n, confirm, err := src.ReadAtProvisional(ctx, make([]byte, 4096), 2*prefixPart)
	if err != nil || n == 0 || confirm == nil {
		t.Fatalf("early read %d %v, confirm %v", n, err, confirm != nil)
	}
	cancel()
	done := make(chan error, 1)
	go func() { _, err := confirm(ctx); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("confirmed after the client left")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("confirmation kept waiting after the client left")
	}
	select {
	case <-f.cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("head article's fetch kept running after the client left")
	}
}

// An early fetch that fails before handing anything out is the read's one
// fetch: its failure goes through the ordinary read's handling instead of a
// second fetch, so one missing article is fetched and reported once.
func TestReadAtProvisionalFailedFetchIsNotRepeated(t *testing.T) {
	var notices atomic.Int32
	f, src, _ := openGatedSource(t, Options{ArticlePrefix: true, OnMissing: func(string) { notices.Add(1) }})
	f.fail, f.early = core.ErrArticleMissing, true
	r := <-readProvisional(src, make([]byte, 4096), 2*prefixPart)
	if !errors.Is(r.err, core.ErrArticleMissing) || r.confirm != nil {
		t.Fatalf("read %d %v, confirm %v", r.n, r.err, r.confirm != nil)
	}
	src.raWG.Wait() // read-ahead starts past the failed article
	if c, n := f.calls(f.gated), notices.Load(); c != 1 || n != 1 {
		t.Fatalf("missing article fetched %d times with %d notices, want once each", c, n)
	}
}

// The failure of the early fetch is handed over even when the setting is
// turned off meanwhile (here, by the first missing notice).
func TestReadAtProvisionalFailureHandedOverAfterSettingOff(t *testing.T) {
	var notices atomic.Int32
	var src *source
	f, src, _ := openGatedSource(t, Options{ArticlePrefix: true, OnMissing: func(string) {
		if notices.Add(1) == 1 {
			src.e.UpdateArticlePrefix(false)
		}
	}})
	f.fail, f.early = core.ErrArticleMissing, true
	r := <-readProvisional(src, make([]byte, 4096), 2*prefixPart)
	if !errors.Is(r.err, core.ErrArticleMissing) || r.confirm != nil {
		t.Fatalf("read %d %v, confirm %v", r.n, r.err, r.confirm != nil)
	}
	src.raWG.Wait()
	if c, n := f.calls(f.gated), notices.Load(); c != 1 || n != 1 {
		t.Fatalf("missing article fetched %d times with %d notices, want once each", c, n)
	}
}

// A confirmation that fails because the read itself was cancelled (a seek,
// a disconnect) says nothing about the copy: early reads stay allowed.
func TestReadAtProvisionalCancelledReadKeepsEarlyReads(t *testing.T) {
	f, src, _ := openGatedSource(t, Options{ArticlePrefix: true})
	ctx, cancel := context.WithCancel(context.Background())
	n, confirm, err := src.ReadAtProvisional(ctx, make([]byte, 4096), 2*prefixPart)
	if err != nil || n == 0 || confirm == nil {
		t.Fatalf("early read %d %v, confirm %v", n, err, confirm != nil)
	}
	cancel()
	if _, err := confirm(context.Background()); err == nil {
		t.Fatal("confirmed after the read was cancelled")
	}
	close(f.release)
	if src.prefixFailed.Load() {
		t.Fatal("a cancelled read turned off early reads for the source")
	}
}

// A playback probe never starts read-ahead, through the early path either.
func TestReadAtProvisionalProbeStartsNoReadAhead(t *testing.T) {
	f, src, _ := openGatedSource(t, Options{ArticlePrefix: true})
	n, confirm, err := src.ReadAtProvisional(core.WithPlaybackProbe(context.Background()), make([]byte, 4096), 2*prefixPart)
	if err != nil || n == 0 || confirm == nil {
		t.Fatalf("early read %d %v, confirm %v", n, err, confirm != nil)
	}
	src.mu.Lock()
	cursors := len(src.cursors)
	src.mu.Unlock()
	close(f.release)
	if _, err := confirm(context.Background()); err != nil {
		t.Fatal(err)
	}
	if cursors != 0 {
		t.Fatalf("%d read-ahead cursors after a probe", cursors)
	}
}

// After early bytes of an article failed their confirmation, a read that
// resumes inside that article gets no early read: the ordinary path
// handles it, as without the setting.
func TestReadAtProvisionalNotAgainAfterFailedConfirmation(t *testing.T) {
	f, src, _ := openGatedSource(t, Options{ArticlePrefix: true})
	f.fail = core.ErrArticleCorrupt
	off := int64(2 * prefixPart)
	r := <-readProvisional(src, make([]byte, 4096), off)
	if r.err != nil || r.confirm == nil {
		t.Fatalf("early read %d %v, confirm %v", r.n, r.err, r.confirm != nil)
	}
	close(f.release)
	if _, err := r.confirm(context.Background()); err == nil {
		t.Fatal("confirmed a failed article")
	}
	again := <-readProvisional(src, make([]byte, 4096), off+int64(r.n))
	if again.confirm != nil {
		t.Fatal("early read granted again inside the article that failed its confirmation")
	}
	if !errors.Is(again.err, core.ErrArticleCorrupt) {
		t.Fatalf("resumed read: %v, want the ordinary failure", again.err)
	}
}
