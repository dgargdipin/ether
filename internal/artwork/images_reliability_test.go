package artwork

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDiskCacheStaysWithinBudgetAcrossRestart(t *testing.T) {
	const n = 6
	imgs := make([][]byte, n)
	for i := range imgs {
		imgs[i] = testPNG(t, color.RGBA{R: uint8(10 + i*30), G: 20, B: 30, A: 255})
	}
	var hits [n]atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := range imgs {
			if r.URL.Path == fmt.Sprintf("/t/p/w500/%d.png", i) {
				hits[i].Add(1)
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(imgs[i])
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// Room for three images, not six.
	budget := int64(len(imgs[0]))*7/2 + 64
	dir := t.TempDir()
	open := func() *Images {
		return NewImages(ImagesOptions{
			Dir:         dir,
			MemoryBytes: 1, // force disk reads
			DiskBytes:   budget,
			HTTPClient:  srv.Client(),
			ImageURL:    func(path, size string) string { return srv.URL + "/t/p/" + size + path },
		})
	}
	im := open()
	ctx := context.Background()
	base := time.Now().Add(-time.Hour)
	for i := 0; i < n; i++ {
		if _, _, err := im.Get(ctx, fmt.Sprintf("/%d.png", i), 500); err != nil {
			t.Fatalf("Get(%d): %v", i, err)
		}
		// Order recency deterministically: later images are newer.
		mod := base.Add(time.Duration(i) * time.Minute)
		_ = os.Chtimes(im.diskPath(fmt.Sprintf("w500/%d.png", i)), mod, mod)
	}
	im.waitBackground()
	im.Close()
	if got := dirSize(dir); got > budget {
		t.Fatalf("disk cache = %d bytes, want <= %d", got, budget)
	}

	// A new store over the same directory serves the retained (newest)
	// images from disk and refetches only what was evicted.
	im = open()
	defer im.Close()
	before := hits[n-1].Load()
	if _, _, err := im.Get(ctx, fmt.Sprintf("/%d.png", n-1), 500); err != nil {
		t.Fatalf("Get after restart: %v", err)
	}
	if hits[n-1].Load() != before {
		t.Fatal("newest image was refetched after restart; want it served from disk")
	}
	if _, err := os.Stat(im.diskPath("w500/0.png")); err == nil {
		t.Fatal("oldest image survived eviction")
	}
	if _, _, err := im.Get(ctx, "/0.png", 500); err != nil {
		t.Fatalf("Get evicted image: %v", err)
	}
	if hits[0].Load() != 2 {
		t.Fatalf("evicted image upstream hits = %d, want 2", hits[0].Load())
	}
}

// Eviction runs off the request path: with it held open mid-eviction, a
// concurrent write still returns at once.
func TestEvictionIsOffTheRequestPath(t *testing.T) {
	entered := make(chan string, 4)
	release := make(chan struct{})
	var once sync.Once
	im := NewImages(ImagesOptions{Dir: t.TempDir(), DiskBytes: 100, evictHook: func(p string) {
		once.Do(func() { entered <- p; <-release })
	}})
	defer im.Close()
	im.writeDisk("a", bytes.Repeat([]byte{1}, 60))
	im.writeDisk("b", bytes.Repeat([]byte{2}, 60)) // 120 > 100: eviction starts
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("eviction did not start")
	}
	done := make(chan struct{})
	go func() {
		im.writeDisk("c", bytes.Repeat([]byte{3}, 10))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("writeDisk blocked behind eviction")
	}
	close(release)
	im.waitBackground()
	if used := dirSize(im.o.Dir); used > 100 {
		t.Fatalf("disk cache = %d bytes, want <= 100", used)
	}
}

// A file rewritten while eviction is paused on it is not deleted, and the
// byte accounting matches the directory afterwards.
func TestWriteDuringEvictionKeepsFreshFileAndAccounting(t *testing.T) {
	entered := make(chan string, 4)
	release := make(chan struct{})
	var once sync.Once
	im := NewImages(ImagesOptions{Dir: t.TempDir(), DiskBytes: 100, evictHook: func(p string) {
		once.Do(func() { entered <- p; <-release })
	}})
	defer im.Close()
	im.writeDisk("a", bytes.Repeat([]byte{1}, 60))
	im.writeDisk("b", bytes.Repeat([]byte{2}, 60))
	var victim string
	select {
	case victim = <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("eviction did not start")
	}
	if victim != im.diskPath("a") {
		t.Fatalf("victim = %s, want the oldest file", victim)
	}
	fresh := bytes.Repeat([]byte{9}, 40)
	im.writeDisk("a", fresh) // replaces the file eviction is about to delete
	close(release)
	im.waitBackground()

	got, err := os.ReadFile(im.diskPath("a"))
	if err != nil || !bytes.Equal(got, fresh) {
		t.Fatalf("freshly written file was lost or changed: %v", err)
	}
	if _, err := os.Stat(im.diskPath("b")); err == nil {
		t.Fatal("older file b survived; eviction should have taken it instead")
	}
	im.diskMu.Lock()
	used := im.diskUsed
	im.diskMu.Unlock()
	if want := dirSize(im.o.Dir); used != want || used > 100 {
		t.Fatalf("tracked %d bytes, directory holds %d, cap 100", used, want)
	}
}

// A cache left over budget by an earlier run is brought within it on open,
// without any write.
func TestOpenReconcilesOversizedDiskCache(t *testing.T) {
	dir := t.TempDir()
	prev := NewImages(ImagesOptions{Dir: dir, DiskBytes: 1 << 20})
	base := time.Now().Add(-time.Hour)
	for i := 0; i < 4; i++ {
		key := fmt.Sprintf("k%d", i)
		prev.writeDisk(key, bytes.Repeat([]byte{byte(i)}, 32))
		mod := base.Add(time.Duration(i) * time.Minute)
		_ = os.Chtimes(prev.diskPath(key), mod, mod)
	}
	prev.Close()
	stale := filepath.Join(dir, "stale.tmp") // an interrupted write from an earlier run
	if err := os.WriteFile(stale, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(stale, old, old)
	if got := dirSize(dir); got != 128 {
		t.Fatalf("setup: %d bytes", got)
	}

	im := NewImages(ImagesOptions{Dir: dir, DiskBytes: 64})
	defer im.Close()
	im.waitBackground()
	if got := dirSize(dir); got > 64 {
		t.Fatalf("disk cache = %d bytes after open, want <= 64", got)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Error("stale tmp file was not cleaned up")
	}
	// The newest file is the one kept.
	for i, want := range []bool{false, false, false, true} {
		_, err := os.Stat(im.diskPath(fmt.Sprintf("k%d", i)))
		if (err == nil) != want {
			t.Errorf("k%d present = %v, want %v", i, err == nil, want)
		}
	}
	im.diskMu.Lock()
	used := im.diskUsed
	im.diskMu.Unlock()
	if used != dirSize(dir) {
		t.Fatalf("tracked %d bytes, directory holds %d", used, dirSize(dir))
	}
}

func TestPendingFetchesAreCappedCoalescedAndCancelledOnClose(t *testing.T) {
	release := make(chan struct{})
	var active, peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		<-release
		http.NotFound(w, r)
	}))
	defer srv.Close()
	defer close(release)

	im := NewImages(ImagesOptions{
		Dir:         t.TempDir(),
		MemoryBytes: 1,
		HTTPClient:  srv.Client(),
		ImageURL:    func(path, size string) string { return srv.URL + "/t/p/" + size + path },
	})
	cached := testPNG(t, color.RGBA{R: 255, A: 255})
	im.writeDisk("w500/retained.png", cached)
	ctx := context.Background()
	errs := make(chan error, maxImmutablePending+1)
	for i := 0; i < maxImmutablePending; i++ {
		go func(i int) {
			_, _, err := im.Get(ctx, fmt.Sprintf("/%d.png", i), 500)
			errs <- err
		}(i)
	}
	deadline := time.Now().Add(5 * time.Second)
	for im.inflight.Len() < maxImmutablePending {
		if time.Now().After(deadline) {
			t.Fatalf("only %d fetches admitted", im.inflight.Len())
		}
		time.Sleep(time.Millisecond)
	}

	// Handlers of cancelled requests linger, so judge the concurrency cap
	// while the fetches are still live.
	time.Sleep(50 * time.Millisecond)
	if got := int(peak.Load()); got > maxImmutableFetches {
		t.Fatalf("upstream saw %d concurrent fetches, want <= %d", got, maxImmutableFetches)
	}

	diskCtx, cancelDisk := context.WithTimeout(ctx, time.Second)
	defer cancelDisk()
	if got, _, err := im.Get(diskCtx, "/retained.png", 500); err != nil || !bytes.Equal(got, cached) {
		t.Fatalf("cached poster failed with a full download queue: %v", err)
	}

	// A new distinct key is refused at once, not parked for 30 s.
	start := time.Now()
	if _, _, err := im.Get(ctx, "/extra.png", 500); !errors.Is(err, ErrBusy) {
		t.Fatalf("over-cap Get error = %v, want ErrBusy", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("over-cap Get waited instead of failing fast")
	}
	// A key already in flight still joins, even at capacity.
	go func() {
		_, _, err := im.Get(ctx, "/0.png", 500)
		errs <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if im.inflight.Len() != maxImmutablePending {
		t.Fatalf("same-key request changed in-flight keys to %d", im.inflight.Len())
	}

	closed := make(chan struct{})
	go func() { im.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not cancel admitted fetches")
	}
	for i := 0; i < maxImmutablePending+1; i++ {
		select {
		case err := <-errs:
			if !errors.Is(err, context.Canceled) && !errors.Is(err, errClosed) {
				t.Fatalf("admitted fetch was not cancelled: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("waiter was not released by Close")
		}
	}
	if n := im.inflight.Len(); n != 0 {
		t.Fatalf("%d fetches still in flight after Close", n)
	}
	if _, _, err := im.Get(ctx, "/after.png", 500); err == nil {
		t.Fatal("Get after Close succeeded")
	}
}

func TestDetachedFetchSurvivesCallerCancellation(t *testing.T) {
	img := testPNG(t, color.RGBA{R: 9, G: 9, B: 9, A: 255})
	release := make(chan struct{})
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-release
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(img)
	}))
	defer srv.Close()
	im := NewImages(ImagesOptions{
		HTTPClient: srv.Client(),
		ImageURL:   func(path, size string) string { return srv.URL + "/t/p/" + size + path },
	})
	defer im.Close()

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, _, err := im.Get(ctx, "/slow.png", 500)
		errc <- err
	}()
	for hits.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller error = %v", err)
	}
	close(release)
	im.waitBackground()
	got, _, err := im.Get(context.Background(), "/slow.png", 500)
	if err != nil || !bytes.Equal(got, img) {
		t.Fatalf("Get after cancelled caller: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1 (the detached fetch filled the cache)", hits.Load())
	}
}

func TestSlowSuccessDoesNotClearNewerHostPause(t *testing.T) {
	img := testPNG(t, color.RGBA{R: 5, G: 6, B: 7, A: 255})
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/t/p/w500/slow.png":
			close(slowStarted)
			<-releaseSlow
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(img)
		case "/t/p/w500/limited.png":
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(img)
		}
	}))
	defer srv.Close()
	clock := newFakeClock()
	im := NewImages(ImagesOptions{
		HTTPClient: srv.Client(),
		ImageURL:   func(path, size string) string { return srv.URL + "/t/p/" + size + path },
		Now:        clock.Now,
	})
	defer im.Close()
	ctx := context.Background()

	slowDone := make(chan error, 1)
	go func() {
		_, _, err := im.Get(ctx, "/slow.png", 500)
		slowDone <- err
	}()
	<-slowStarted
	if _, _, err := im.Get(ctx, "/limited.png", 500); err == nil {
		t.Fatal("expected the 429")
	}
	close(releaseSlow)
	if err := <-slowDone; err != nil {
		t.Fatalf("slow success: %v", err)
	}

	before := hits.Load()
	if _, _, err := im.Get(ctx, "/next.png", 500); err == nil {
		t.Fatal("next key reached the CDN during the Retry-After pause")
	}
	if hits.Load() != before {
		t.Fatal("the slow success cleared the newer host pause")
	}

	// Burst recovery: once the pause lapses, fetching resumes and a later
	// success clears the host entry.
	clock.Advance(61 * time.Second)
	if _, _, err := im.Get(ctx, "/next.png", 500); err != nil {
		t.Fatalf("Get after the pause: %v", err)
	}
	if _, paused := im.hostPausedUntil(urlHost(srv.URL), clock.Now()); paused {
		t.Fatal("host still paused after a success that began after the pause")
	}
}

func TestImmutableCDNGentleBackoffWithoutRetryAfter(t *testing.T) {
	img := testPNG(t, color.RGBA{R: 120, G: 80, B: 40, A: 255})
	var status atomic.Int32
	status.Store(http.StatusTooManyRequests)
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if code := int(status.Load()); code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(img)
	}))
	defer srv.Close()

	clock := newFakeClock()
	im := NewImages(ImagesOptions{
		Dir:        t.TempDir(),
		HTTPClient: srv.Client(),
		ImageURL:   func(path, size string) string { return srv.URL + "/t/p/" + size + path },
		Now:        clock.Now,
	})
	defer im.Close()

	ctx := context.Background()
	if _, _, err := im.Get(ctx, "/burst.png", 500); err == nil {
		t.Fatal("expected 429 error on first fetch")
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}

	// Host recovers after the short immutable backoff window (5s), not 15m.
	status.Store(http.StatusOK)
	clock.Advance(immutableHostBackoffDefault + time.Second)
	got, _, err := im.Get(ctx, "/burst.png", 500)
	if err != nil {
		t.Fatalf("Get after short backoff failed: %v", err)
	}
	if !bytes.Equal(got, img) {
		t.Fatal("unexpected image bytes after recovery")
	}
	if hits.Load() != 2 {
		t.Fatalf("hits after recovery = %d, want 2", hits.Load())
	}
}

func diskAccounted(im *Images) int64 {
	im.diskMu.Lock()
	defer im.diskMu.Unlock()
	return im.diskUsed
}

func seedDiskCache(t *testing.T, dir string, sizes map[string]int) {
	t.Helper()
	prev := NewImages(ImagesOptions{Dir: dir, DiskBytes: 1 << 20})
	base := time.Now().Add(-time.Hour)
	i := 0
	for key, n := range sizes {
		prev.writeDisk(key, bytes.Repeat([]byte{1}, n))
		mod := base.Add(time.Duration(i) * time.Minute)
		_ = os.Chtimes(prev.diskPath(key), mod, mod)
		i++
	}
	prev.Close()
}

// A file deleted or replaced between reconcile's scan and its indexing is
// counted as it is on disk now, not as the scan saw it.
func TestReconcileHandlesConcurrentDeleteAndReplace(t *testing.T) {
	dir := t.TempDir()
	seedDiskCache(t, dir, map[string]int{"gone": 32, "swap": 10, "keep": 20})
	var open *Images
	ready := make(chan struct{})
	open = NewImages(ImagesOptions{Dir: dir, DiskBytes: 1 << 20, scanHook: func() {
		<-ready // the store is assigned once ready is closed
		_ = os.Remove(open.diskPath("gone"))
		_ = os.WriteFile(open.diskPath("swap"), bytes.Repeat([]byte{2}, 50), 0o644)
	}})
	close(ready)
	defer open.Close()
	open.waitBackground()
	if got, want := diskAccounted(open), dirSize(dir); got != want || got != 70 {
		t.Fatalf("accounted %d bytes, disk has %d, want 70 (deleted file excluded, replacement at its new size)", got, want)
	}
}

// Reconcile holds the request-facing lock in short chunks: between chunks the
// lock is free and a write goes through.
func TestReconcileLockIsBounded(t *testing.T) {
	dir := t.TempDir()
	sizes := map[string]int{}
	for i := 0; i < reconcileChunk*3; i++ {
		sizes[fmt.Sprintf("k%d", i)] = 1
	}
	seedDiskCache(t, dir, sizes)
	var open *Images
	ready := make(chan struct{})
	free := 0
	wrote := false
	im := NewImages(ImagesOptions{Dir: dir, DiskBytes: 1 << 20, chunkHook: func() {
		<-ready
		if open.diskMu.TryLock() {
			free++
			open.diskMu.Unlock()
		}
		if !wrote {
			wrote = true
			open.writeDisk("live", []byte("live"))
		}
	}})
	open = im
	close(ready)
	defer im.Close()
	im.waitBackground()
	if free < 2 {
		t.Fatalf("lock was free between %d chunk boundaries, want 2", free)
	}
	if got, want := diskAccounted(im), dirSize(dir); got != want {
		t.Fatalf("accounted %d, disk %d", got, want)
	}
}

// A file that cannot be unlinked stays accounted for, and eviction moves on to
// other entries instead of dropping it from the index.
func TestFailedUnlinkStaysAccountedAndEvictionContinues(t *testing.T) {
	var stuckPath string
	im := NewImages(ImagesOptions{Dir: t.TempDir(), DiskBytes: 100, removeHook: func(p string) error {
		if p == stuckPath {
			return errors.New("EPERM")
		}
		return nil
	}})
	defer im.Close()
	stuckPath = im.diskPath("a")
	im.writeDisk("a", bytes.Repeat([]byte{1}, 80)) // oldest, cannot be removed
	im.writeDisk("b", bytes.Repeat([]byte{2}, 40)) // 120 > 100: eviction runs
	im.waitBackground()
	if _, err := os.Stat(stuckPath); err != nil {
		t.Fatal("stuck file should still be on disk")
	}
	if _, err := os.Stat(im.diskPath("b")); err == nil {
		t.Fatal("eviction stopped at the stuck file instead of moving on to b")
	}
	if got, want := diskAccounted(im), dirSize(im.o.Dir); got != want || got != 80 {
		t.Fatalf("accounted %d bytes, disk has %d, want 80", got, want)
	}
	// Invalidation of a file that will not unlink keeps it accounted too.
	im.removeDisk(stuckPath)
	if got := diskAccounted(im); got != 80 {
		t.Fatalf("after failed invalidate accounted %d, want 80", got)
	}
}

func TestReconcileKeepsAFileReadAfterScan(t *testing.T) {
	dir := t.TempDir()
	im := NewImages(ImagesOptions{Dir: dir, DiskBytes: 1000})
	im.waitBackground()
	im.writeDisk("read", bytes.Repeat([]byte{1}, 60))
	im.writeDisk("other", bytes.Repeat([]byte{2}, 60))
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(im.diskPath("read"), old, old); err != nil {
		t.Fatal(err)
	}
	im.Close()

	scanned, resume := make(chan struct{}), make(chan struct{})
	reopened := NewImages(ImagesOptions{Dir: dir, DiskBytes: 100, scanHook: func() {
		close(scanned)
		<-resume
	}})
	defer reopened.Close()
	var once sync.Once
	defer once.Do(func() { close(resume) })
	select {
	case <-scanned:
	case <-time.After(5 * time.Second):
		t.Fatal("startup scan did not finish")
	}
	if _, _, ok := reopened.readDiskRaw("read"); !ok {
		t.Fatal("could not read the old file during reconciliation")
	}
	once.Do(func() { close(resume) })
	reopened.waitBackground()
	if _, err := os.Stat(reopened.diskPath("read")); err != nil {
		t.Fatalf("recently read file was evicted: %v", err)
	}
	if got, want := diskAccounted(reopened), dirSize(dir); got != 60 || got != want {
		t.Fatalf("accounted %d bytes, disk has %d, want 60", got, want)
	}
}
