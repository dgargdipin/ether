package artwork

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"
	"time"
	"weak"

	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

// A variant keyed through a noted digest is the same cache entry that hashing
// equal bytes finds, and the ETag from the noted digest is the hashed one.
func TestVariantKeyFromNotedDigest(t *testing.T) {
	im := NewImages(ImagesOptions{Dir: t.TempDir()})
	defer im.Close()
	renders := 0
	render := func(out string) func(context.Context) ([]byte, string, error) {
		return func(context.Context) ([]byte, string, error) {
			renders++
			return []byte(out), "image/jpeg", nil
		}
	}
	ctx := kitimages.TrackCachePolicy(context.Background())
	first, _, err := im.Variant(ctx, []byte("source image"), "image/jpeg", "t1", render("first variant"))
	if err != nil {
		t.Fatal(err)
	}
	// first is the store's entry, noted for ctx: its digest keys this variant.
	second, ct, err := im.Variant(ctx, first, "image/jpeg", "t2", render("second variant"))
	if err != nil || string(second) != "second variant" {
		t.Fatalf("second variant %q %v", second, err)
	}
	again, _, err := im.Variant(context.Background(), append([]byte(nil), first...), "image/jpeg", "t2", func(context.Context) ([]byte, string, error) {
		t.Fatal("equal source bytes rendered again: the noted digest gave another key")
		return nil, "", nil
	})
	if err != nil || string(again) != "second variant" || renders != 2 {
		t.Fatalf("again %q %v, renders %d", again, err, renders)
	}
	if kitimages.DigestOf(ctx, second) == nil || kitimages.DigestOf(ctx, first) == nil {
		t.Fatal("the store did not note its entries for the request")
	}
	if got, want := kitimages.ETagFor(ctx, second, ct), kitimages.ETag(second, ct); got != want {
		t.Fatalf("ETag from the noted digest %s, want %s", got, want)
	}
	// A warm hit is noted too.
	ctx2 := kitimages.TrackCachePolicy(context.Background())
	warm, _, err := im.Variant(ctx2, append([]byte(nil), first...), "image/jpeg", "t2", render("unused"))
	if err != nil || kitimages.DigestOf(ctx2, warm) == nil || kitimages.ETagFor(ctx2, warm, ct) != kitimages.ETag(warm, ct) || renders != 2 {
		t.Fatalf("warm hit: %v, renders %d", err, renders)
	}
}

// With the artwork vault, a variant of kept source artwork is kept. Variant
// decides that from the source's noted digest: the same answer as hashing.
func TestVaultVariantKeptFromNotedDigest(t *testing.T) {
	db := artworkTestDB(t)
	im := NewImages(ImagesOptions{Database: db, Node: "test", PackDir: t.TempDir()})
	defer im.Close()
	<-im.vault.initialized
	sources := map[string]bool{"src/kept": true, "src/working": false}
	for key, kept := range sources {
		if err := im.vault.put(context.Background(), artworkKey(key), []byte("source image "+key), "image/jpeg", kept, time.Now(), false); err != nil {
			t.Fatal(err)
		}
	}
	variantKeys := map[string]string{}
	for key := range sources {
		ctx := kitimages.TrackCachePolicy(context.Background())
		src, _, err := im.get(ctx, key, func(context.Context) ([]byte, string, error) {
			t.Fatal("vault entry not found")
			return nil, "", nil
		})
		if err != nil || kitimages.DigestOf(ctx, src) == nil {
			t.Fatalf("%s: %v, noted %v", key, err, kitimages.DigestOf(ctx, src) != nil)
		}
		if _, _, err := im.Variant(ctx, src, "image/jpeg", "t", func(context.Context) ([]byte, string, error) {
			return []byte("variant of " + key), "image/jpeg", nil
		}); err != nil {
			t.Fatal(err)
		}
		variantKeys[key] = fmt.Sprintf("image-variant-v1/%x/%s/%s", sha256.Sum256(src), "image/jpeg", "t")
	}
	im.Close() // flushes queued pack writes
	for key, want := range sources {
		var kept bool
		if err := db.QueryRow(`SELECT kept FROM artwork_entries WHERE node=? AND key=?`, "test", artworkKey(variantKeys[key])).Scan(&kept); err != nil {
			t.Fatalf("variant of %s not stored: %v", key, err)
		}
		if kept != want {
			t.Fatalf("variant of %s kept=%v, want %v", key, kept, want)
		}
	}
}

// Requests that first use a cached entry at the same moment share one
// Digest (run with -race).
func TestConcurrentFirstUseSharesDigest(t *testing.T) {
	im := NewImages(ImagesOptions{Dir: t.TempDir()})
	defer im.Close()
	load := func(context.Context) ([]byte, string, error) { return []byte("cached image bytes"), "image/jpeg", nil }
	// Cached without a tracking request: no Digest yet.
	if _, _, err := im.get(context.Background(), "k", load); err != nil {
		t.Fatal(err)
	}
	const n = 8
	var ready, start sync.WaitGroup
	ready.Add(n)
	start.Add(1)
	digests := make([]*kitimages.Digest, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			ctx := kitimages.TrackCachePolicy(context.Background())
			ready.Done()
			start.Wait()
			data, ct, err := im.get(ctx, "k", load)
			if err != nil {
				t.Error(err)
				return
			}
			digests[i] = kitimages.DigestOf(ctx, data)
			if kitimages.ETagFor(ctx, data, ct) != kitimages.ETag(data, ct) || kitimages.SumFor(ctx, data) != sha256.Sum256(data) {
				t.Error("digest of the shared entry differs from hashing")
			}
		})
	}
	ready.Wait()
	start.Done()
	wg.Wait()
	for i, d := range digests {
		if d == nil || d != digests[0] {
			t.Fatalf("request %d noted digest %p, request 0 %p; want one shared Digest", i, d, digests[0])
		}
	}
}

// An entry replaced under the same key while a request still holds the old
// bytes: the request's digests answer for each slice's own bytes.
func TestReplacedEntryGetsItsOwnDigest(t *testing.T) {
	im := NewImages(ImagesOptions{Dir: t.TempDir()})
	defer im.Close()
	body := "old artwork"
	load := func(context.Context) ([]byte, string, error) { return []byte(body), "image/jpeg", nil }
	ctx := kitimages.TrackCachePolicy(context.Background())
	old, ct, err := im.get(ctx, "k", load)
	if err != nil {
		t.Fatal(err)
	}
	oldTag := kitimages.ETagFor(ctx, old, ct)
	im.mu.Lock()
	im.items.Remove("k")
	im.mu.Unlock()
	im.removeDisk(im.diskPath("k"))
	body = "new artwork" // same length as the old bytes
	cur, _, err := im.get(ctx, "k", load)
	if err != nil || string(cur) != body {
		t.Fatalf("replacement %q %v", cur, err)
	}
	// Both slices are noted, each with its own Digest.
	if dOld, dNew := kitimages.DigestOf(ctx, old), kitimages.DigestOf(ctx, cur); dOld == nil || dNew == nil || dOld == dNew {
		t.Fatalf("noted digests: old %p, new %p; want two distinct ones", dOld, dNew)
	}
	if got := kitimages.ETagFor(ctx, cur, ct); got != kitimages.ETag(cur, ct) || got == oldTag {
		t.Fatalf("replacement ETag %s, old %s; want the hash of the new bytes", got, oldTag)
	}
	if kitimages.SumFor(ctx, cur) != sha256.Sum256(cur) || kitimages.ETagFor(ctx, old, ct) != oldTag || string(old) != "old artwork" {
		t.Fatal("a held slice's digest changed with the replacement")
	}
}

// A slow detached immutable fetch must not pin evicted artwork buffers from
// the leader request's noted digests after the leader request ends.
func TestDetachedImmutableFetchDoesNotPinEvictedDigest(t *testing.T) {
	firstBody := testPNG(t, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	secondBody := testPNG(t, color.RGBA{R: 99, G: 88, B: 77, A: 255})
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/t/p/w500/first.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(firstBody)
		case "/t/p/w500/second.png":
			close(entered)
			<-release
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(secondBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	im := NewImages(ImagesOptions{
		Dir:        t.TempDir(),
		HTTPClient: srv.Client(),
		ImageURL:   func(p, size string) string { return srv.URL + "/t/p/" + size + p },
	})
	defer im.Close()
	defer unlock()

	var weakByte weak.Pointer[byte]
	func() {
		reqCtx, cancel := context.WithCancel(kitimages.TrackCachePolicy(context.Background()))
		defer cancel()

		got, _, err := im.Get(reqCtx, "/first.png", 500)
		if err != nil {
			t.Fatal(err)
		}
		if kitimages.DigestOf(reqCtx, got) == nil {
			t.Fatal("first image was not noted on the request context")
		}
		weakByte = weak.Make(&got[0])

		done := make(chan error, 1)
		go func() {
			_, _, err := im.Get(reqCtx, "/second.png", 500)
			done <- err
		}()
		<-entered
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("second Get err = %v, want context.Canceled", err)
		}
	}()

	im.InvalidateTMDB([]string{"/first.png"})

	collected := false
	for range 10 {
		runtime.GC()
		if weakByte.Value() == nil {
			collected = true
			break
		}
	}
	unlock()
	if !collected {
		t.Fatal("evicted artwork buffer stayed pinned while a detached fetch was still in flight")
	}
}
