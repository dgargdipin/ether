package artwork

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func artworkTestDB(t testing.TB) *sql.DB {
	t.Helper()
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func artworkTestPack(t testing.TB) *packStore {
	t.Helper()
	v := &packStore{
		db: artworkTestDB(t), node: "test", dir: t.TempDir(), log: slog.Default(),
		files: make(map[string]*os.File), initialized: make(chan struct{}),
	}
	v.ready.Store(true)
	close(v.initialized)
	t.Cleanup(func() {
		if v.active != nil {
			_ = v.active.Close()
		}
		for _, f := range v.files {
			_ = f.Close()
		}
	})
	return v
}

func TestArtworkPackRecoveryBudgetAndMigration(t *testing.T) {
	ctx := context.Background()
	v := artworkTestPack(t)
	put := func(key string, data []byte, kept bool, used time.Time) {
		t.Helper()
		if err := v.put(ctx, artworkKey(key), data, "image/jpeg", kept, used, false); err != nil {
			t.Fatal(err)
		}
	}
	check := func(key string, want []byte) {
		t.Helper()
		data, ct, _, ok := v.read(ctx, artworkKey(key))
		if ok != (want != nil) || !bytes.Equal(data, want) || ok && ct != "image/jpeg" {
			t.Fatalf("read %q = %q, %q, %v", key, data, ct, ok)
		}
	}
	now := time.Now()
	kept := []byte("kept poster")
	working := bytes.Repeat([]byte("working"), 100)
	put("kept", kept, true, now)
	put("old", working, false, now.Add(-time.Hour))
	put("recent", working, false, now)
	check("kept", kept)
	check("old", working)
	pack, durableEnd := v.activeName, v.end
	if _, err := v.active.WriteAt([]byte("uncommitted append"), durableEnd); err != nil {
		t.Fatal(err)
	}
	if err := v.active.Close(); err != nil {
		t.Fatal(err)
	}
	v.active, v.activeName, v.end = nil, "", 0
	if err := v.recover(ctx); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(v.dir, pack))
	if err != nil || fi.Size() != durableEnd {
		t.Fatalf("torn tail remains: %v, %v", fi, err)
	}
	check("recent", working)

	v.limit.Store(int64(len(working) + len(kept)))
	if err := v.maintain(ctx); err != nil {
		t.Fatal(err)
	}
	check("old", nil)
	check("recent", working)
	v.limit.Store(1)
	if err := v.maintain(ctx); err != nil {
		t.Fatal(err)
	}
	check("recent", nil)
	check("kept", kept)
	stats, err := v.stats(ctx)
	if err != nil || stats.TotalBytes != int64(len(kept)) || stats.KeptBytes != int64(len(kept)) || stats.WorkingBytes != 0 || stats.Images != 1 || stats.Packs != 1 {
		t.Fatalf("index and pack disagree: %+v, %v", stats, err)
	}

	legacy := filepath.Join(t.TempDir(), "images")
	old := &Images{o: ImagesOptions{Dir: legacy}}
	path := old.diskPath("w780/poster.jpg")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	jpegPrefix := []byte{0xff, 0xd8, 0xff, 0xe0}
	if err := os.WriteFile(path, jpegPrefix, 0600); err != nil {
		t.Fatal(err)
	}
	if err := v.migrate(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	check("w780/poster.jpg", jpegPrefix)
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy directory remains: %v", err)
	}
}

type artworkRoundTripper func(*http.Request) (*http.Response, error)

func (rt artworkRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }

func TestArtworkVaultCoalescesSourcesAndVariantsAcrossRestarts(t *testing.T) {
	ctx := context.Background()
	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a/oQAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}
	var fetches, renders atomic.Int64
	opts := ImagesOptions{Database: artworkTestDB(t), Node: "test", PackDir: t.TempDir(), MemoryBytes: 1,
		HTTPClient: &http.Client{Transport: artworkRoundTripper(func(r *http.Request) (*http.Response, error) {
			fetches.Add(1)
			if !strings.Contains(r.URL.Path, "/w780/") {
				t.Errorf("unexpected master URL %s", r.URL)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"image/png"}}, Body: io.NopCloser(bytes.NewReader(png))}, nil
		})},
	}
	use := func(im *Images) {
		t.Helper()
		src, ct, err := im.Get(ctx, "/poster.png", 780)
		if err != nil || !bytes.Equal(src, png) {
			t.Errorf("master = %d bytes, %v", len(src), err)
			return
		}
		out, wantType, err := im.Variant(ctx, src, ct, "fixture", func(context.Context) ([]byte, string, error) {
			renders.Add(1)
			return []byte("variant"), "image/test", nil
		})
		if err != nil || string(out) != "variant" || wantType != "image/test" {
			t.Errorf("variant = %q %q %v", out, wantType, err)
		}
	}
	im := NewImages(opts)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() { use(im) })
	}
	wg.Wait()
	im.Close()
	reopened := NewImages(opts)
	defer reopened.Close()
	use(reopened)
	if fetches.Load() != 1 || renders.Load() != 1 {
		t.Fatalf("fetches %d, renders %d", fetches.Load(), renders.Load())
	}
}

func TestArtworkVaultUpgradesLegacyMaster(t *testing.T) {
	ctx := WithArtworkRole(t.Context(), "backdrop")
	var originalHits atomic.Int32
	im := NewImages(ImagesOptions{Database: artworkTestDB(t), Node: "test", PackDir: t.TempDir(),
		HTTPClient: &http.Client{Transport: artworkRoundTripper(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/t/p/original/art.jpg" {
				t.Errorf("unexpected CDN request %s", r.URL.Path)
			}
			originalHits.Add(1)
			var original bytes.Buffer
			if err := jpeg.Encode(&original, image.NewGray(image.Rect(0, 0, 1920, 1080)), nil); err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"image/jpeg"}}, Body: io.NopCloser(&original)}, nil
		})},
	})
	defer im.Close()
	<-im.vault.initialized
	var old bytes.Buffer
	if err := jpeg.Encode(&old, image.NewGray(image.Rect(0, 0, 780, 439)), nil); err != nil {
		t.Fatal(err)
	}
	if err := im.vault.put(ctx, artworkKey(tmdbMasterPrefix+"/art.jpg"), old.Bytes(), "image/jpeg", false, time.Now(), false); err != nil {
		t.Fatal(err)
	}
	for _, req := range []struct{ width, want int }{{500, 500}, {1920, 1920}, {3840, 1920}, {500, 500}} {
		data, _, err := im.Get(ctx, "/art.jpg", req.width)
		cfg, decodeErr := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil || decodeErr != nil || cfg.Width != req.want {
			t.Fatalf("request %d: got width %d, want %d, fetch %v, decode %v", req.width, cfg.Width, req.want, err, decodeErr)
		}
	}
	if got := originalHits.Load(); got != 1 {
		t.Fatalf("fetched original %d times, want once", got)
	}
}

func TestInvalidateTMDBRemovesVaultEntriesForPath(t *testing.T) {
	ctx := CachedArtworkOnly(t.Context())
	im := NewImages(ImagesOptions{Database: artworkTestDB(t), Node: "test", PackDir: t.TempDir()})
	defer im.Close()
	<-im.vault.initialized
	data := []byte("cached artwork")
	for _, key := range []string{tmdbMasterPrefix + "/refresh.jpg", "w780/refresh.jpg", tmdbMasterPrefix + "/keep.jpg"} {
		if err := im.vault.put(ctx, artworkKey(key), data, "image/jpeg", true, time.Now(), false); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := im.Get(ctx, "/refresh.jpg", 780); err != nil {
		t.Fatal(err)
	}
	im.InvalidateTMDB([]string{"/refresh.jpg"})
	if _, _, err := im.Get(ctx, "/refresh.jpg", 780); err != ErrNotFound {
		t.Fatalf("invalidated image: got %v, want %v", err, ErrNotFound)
	}
	if got, _, err := im.Get(ctx, "/keep.jpg", 780); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("unrelated kept image: got %q, %v", got, err)
	}
}

func BenchmarkCachedArtwork(b *testing.B) {
	data := bytes.Repeat([]byte{0xff, 0xd8, 0xff, 0xe0}, 15<<10)
	ctx := context.Background()
	key := "w780/poster.jpg"
	v := artworkTestPack(b)
	if err := v.put(ctx, artworkKey(key), data, "image/jpeg", false, time.Now(), false); err != nil {
		b.Fatal(err)
	}
	old := NewImages(ImagesOptions{Dir: b.TempDir()})
	defer old.Close()
	old.writeDisk(key, data)
	b.Run("file-per-image", func(b *testing.B) {
		for b.Loop() {
			if _, _, ok := old.readDisk(key); !ok {
				b.Fatal("old cache miss")
			}
		}
	})
	b.Run("pack-and-index", func(b *testing.B) {
		hash := artworkKey(key)
		for b.Loop() {
			if _, _, _, ok := v.read(ctx, hash); !ok {
				b.Fatal("vault miss")
			}
		}
	})
}

func TestLoadedTMDBPosterRetainsPixelsAfterVaultRestart(t *testing.T) {
	var poster bytes.Buffer
	if err := jpeg.Encode(&poster, image.NewRGBA(image.Rect(0, 0, 10, 16)), nil); err != nil {
		t.Fatal(err)
	}
	opts := ImagesOptions{Database: artworkTestDB(t), PackDir: t.TempDir(), Node: "test"}
	im := NewImages(opts)
	_, _, err := im.GetLoaded(t.Context(), "w780/p.jpg", func(context.Context) ([]byte, string, error) {
		return poster.Bytes(), "image/jpeg", nil
	})
	im.Close()
	if err != nil {
		t.Fatal(err)
	}
	im = NewImages(opts)
	t.Cleanup(im.Close)
	ctx := WithArtworkRole(CachedArtworkOnly(t.Context()), "poster")
	data, contentType, err := im.Get(ctx, "/p.jpg", 500)
	if err != nil || contentType != "image/jpeg" || !bytes.Equal(data, poster.Bytes()) {
		t.Fatalf("reopened poster = %d bytes, %q, %v", len(data), contentType, err)
	}
}

func TestArtworkRequestsServeWhilePackSyncIsBlocked(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var syncs atomic.Int64
	open := func() { close(release) }
	var releaseOnce sync.Once
	db := artworkTestDB(t)
	opts := ImagesOptions{
		Database: db, PackDir: t.TempDir(), Node: "test", MemoryBytes: 1,
		syncPack: func(file *os.File) error {
			if syncs.Add(1) == 1 {
				close(entered)
				<-release
			}
			return file.Sync()
		},
	}
	im := NewImages(opts)
	t.Cleanup(im.Close)
	t.Cleanup(func() { releaseOnce.Do(open) })

	var loads atomic.Int64
	load := func(ctx context.Context, key string) {
		t.Helper()
		data, ct, err := im.GetLoaded(ctx, key, func(context.Context) ([]byte, string, error) {
			loads.Add(1)
			return []byte(key), "image/test", nil
		})
		if string(data) != key || ct != "image/test" || err != nil {
			t.Errorf("read %q = %q, %q, %v", key, data, ct, err)
		}
	}
	load(t.Context(), "first")
	<-entered
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			key := strconv.Itoa(i) + "-cold"
			load(t.Context(), key)
			load(t.Context(), key)
		})
	}
	wg.Wait()
	load(t.Context(), "first")
	if got := loads.Load(); got != 17 {
		t.Fatalf("loader ran %d times, want 17", got)
	}
	stats, err := im.ArtworkStorage(t.Context())
	if err != nil || stats.Images != 0 {
		t.Fatalf("published offsets while Sync was blocked: %+v, %v", stats, err)
	}
	releaseOnce.Do(open)
	im.Close()
	stats, err = im.ArtworkStorage(t.Context())
	if err != nil || stats.Images != 17 || syncs.Load() != 2 {
		t.Fatalf("close did not drain one batch: %+v, syncs %d, %v", stats, syncs.Load(), err)
	}
}
