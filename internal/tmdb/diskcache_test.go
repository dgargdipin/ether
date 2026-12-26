package tmdb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestInvalidResponseIsNotCached(t *testing.T) {
	var available atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if available.Load() {
			fmt.Fprint(w, `{"results":[]}`)
			return
		}
		fmt.Fprint(w, `{"results":{}}`)
	}))
	defer srv.Close()
	ctx := context.Background()
	dir := t.TempDir()
	c := testClient(t, srv, "key", WithCacheDir(dir))
	var out struct{ Results []int }
	if err := c.getJSON(ctx, "/test", nil, &out); err == nil {
		t.Fatal("invalid response decoded")
	}
	available.Store(true)
	if err := c.getJSON(ctx, "/test", nil, &out); err != nil {
		t.Fatalf("memory cache held the invalid response: %v", err)
	}
	// A separate path isolates the disk cache check from the successful write above.
	available.Store(false)
	if err := c.getJSON(ctx, "/restart", nil, &out); err == nil {
		t.Fatal("invalid response decoded before restart")
	}
	c.Close()
	available.Store(true)
	restarted := testClient(t, srv, "key", WithCacheDir(dir))
	if err := restarted.getJSON(ctx, "/restart", nil, &out); err != nil {
		t.Fatalf("disk cache held the invalid response: %v", err)
	}
}

func TestDiskCachePersistsAcrossClientRestarts(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, `{"id":550,"title":"Fjord Harbor","release_date":"1999-10-15"}`)
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "cache", "tmdb")
	ctx := context.Background()

	c1 := testClient(t, srv, "secret-v3-api-key-alpha", WithCacheDir(dir), WithCacheTTL(time.Hour))
	d1, err := c1.MovieDetails(ctx, 550)
	if err != nil {
		t.Fatalf("c1.MovieDetails: %v", err)
	}
	if d1.Title != "Fjord Harbor" || hits.Load() != 1 {
		t.Fatalf("c1 got title=%q hits=%d", d1.Title, hits.Load())
	}

	c1.Close()

	// A fresh client (simulating pod restart, even with a rotated api_key)
	// must serve the fresh entry from disk without contacting TMDB.
	c2 := testClient(t, srv, "secret-v3-api-key-beta", WithCacheDir(dir), WithCacheTTL(time.Hour))
	d2, err := c2.MovieDetails(ctx, 550)
	if err != nil {
		t.Fatalf("c2.MovieDetails: %v", err)
	}
	if d2.Title != "Fjord Harbor" || hits.Load() != 1 {
		t.Fatalf("c2 got title=%q hits=%d, want 1 hit", d2.Title, hits.Load())
	}
}

func TestDiskCacheRevalidatesETagAcrossClientRestarts(t *testing.T) {
	var requests atomic.Int32
	var notModified atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("If-None-Match") == `"etag-v1"` {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"etag-v1"`)
		fmt.Fprint(w, `{"id":550,"title":"Fjord Harbor"}`)
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "tmdb")
	ctx := context.Background()

	c1 := testClient(t, srv, "key-1", WithCacheDir(dir), WithCacheTTL(15*time.Millisecond))
	d1, err := c1.MovieDetails(ctx, 550)
	if err != nil {
		t.Fatalf("c1.MovieDetails: %v", err)
	}
	if d1.Title != "Fjord Harbor" {
		t.Fatalf("c1 title = %q", d1.Title)
	}

	c1.Close()
	time.Sleep(30 * time.Millisecond)

	// Fresh client sees expired disk entry with ETag, sends If-None-Match,
	// receives 304, serves cached body, and refreshes TTL on disk.
	c2 := testClient(t, srv, "key-1", WithCacheDir(dir), WithCacheTTL(time.Hour))
	d2, err := c2.MovieDetails(ctx, 550)
	if err != nil {
		t.Fatalf("c2.MovieDetails: %v", err)
	}
	if d2.Title != "Fjord Harbor" || notModified.Load() != 1 || requests.Load() != 2 {
		t.Fatalf("c2 title=%q 304s=%d reqs=%d", d2.Title, notModified.Load(), requests.Load())
	}

	c2.Close()

	// Third client after restart must now hit the refreshed disk entry without
	// another network request.
	c3 := testClient(t, srv, "key-1", WithCacheDir(dir), WithCacheTTL(time.Hour))
	d3, err := c3.MovieDetails(ctx, 550)
	if err != nil {
		t.Fatalf("c3.MovieDetails: %v", err)
	}
	if d3.Title != "Fjord Harbor" || requests.Load() != 2 {
		t.Fatalf("c3 title=%q reqs=%d, want 2 reqs", d3.Title, requests.Load())
	}
}

func TestDiskCacheNeverWritesAPIKeyToDisk(t *testing.T) {
	const secretKey = "super-secret-tmdb-v3-key-9876543210"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api_key") != secretKey {
			http.Error(w, "missing key", http.StatusUnauthorized)
			return
		}
		w.Header().Set("ETag", `"k1"`)
		fmt.Fprint(w, `{"id":550,"title":"Fjord Harbor"}`)
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "tmdb")
	c := testClient(t, srv, secretKey, WithCacheDir(dir), WithCacheTTL(time.Hour))
	if _, err := c.MovieDetails(context.Background(), 550); err != nil {
		t.Fatalf("MovieDetails: %v", err)
	}

	c.Close()
	assertCacheOmits(t, dir, secretKey)
}

func TestDiskCacheNeverWritesBearerTokenToDisk(t *testing.T) {
	const secretToken = "eyJhbGciOiJIUzI1NiJ9.eyJhdWQiOiJ0bWRiIn0.secret-v4-token"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secretToken {
			http.Error(w, "missing bearer", http.StatusUnauthorized)
			return
		}
		w.Header().Set("ETag", `"bearer-1"`)
		fmt.Fprint(w, `{"id":550,"title":"Fjord Harbor"}`)
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "tmdb")
	c := testClient(t, srv, secretToken, WithCacheDir(dir), WithCacheTTL(time.Hour))
	if _, err := c.MovieDetails(context.Background(), 550); err != nil {
		t.Fatalf("MovieDetails: %v", err)
	}
	c.Close()
	assertCacheOmits(t, dir, secretToken)
}

func assertCacheOmits(t *testing.T, dir, secret string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, diskCacheFilename))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(secret)) {
		t.Fatal("cache database leaked credentials")
	}
	d := newDiskCache(dir, 0, 0)
	defer d.close()
	db, err := d.open(false)
	if err != nil {
		t.Fatal(err)
	}
	var stored []byte
	if err := db.QueryRow("SELECT digest FROM responses").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	var digest [32]byte
	if copy(digest[:], stored) != len(digest) {
		t.Fatalf("stored digest length = %d", len(stored))
	}
	entry, ok := d.get(digest)
	if !ok || len(entry.body) == 0 || bytes.Contains(entry.body, []byte(secret)) {
		t.Fatal("expected cached response without credentials")
	}
}

func TestDiskCacheReadOnlyDirectoryFallsBackToNetwork(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX directory permissions")
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, `{"id":550,"title":"Fjord Harbor"}`)
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "tmdb")
	if err := os.MkdirAll(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	c := testClient(t, srv, "key", WithCacheDir(dir), WithCacheTTL(time.Hour))
	got, err := c.MovieDetails(context.Background(), 550)
	if err != nil || got.Title != "Fjord Harbor" || hits.Load() != 1 {
		t.Fatalf("read-only cache: title=%q hits=%d err=%v", got.Title, hits.Load(), err)
	}
	c.Close()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("read-only cache wrote %d entries", len(entries))
	}
}

func TestDiskCacheBoundsEntriesAndSize(t *testing.T) {
	if got := int64(defaultDiskCacheSlots) * int64(defaultDiskCacheMaxEntry); got > 512<<20 {
		t.Fatalf("default disk cache bound = %d bytes, want <= 512 MiB", got)
	}
	dir := t.TempDir()
	d := newDiskCache(dir, 4, 256)
	defer d.close()

	now := time.Now()
	batch := make(map[int]diskWrite)
	for i := 0; i < 20; i++ {
		dig := cacheDigest(fmt.Sprintf("https://api.example/3/movie/%d", i))
		batch[d.slot(dig)] = diskWrite{digest: dig, entry: cacheEntry{body: []byte(`{"id":1}`), expires: now.Add(time.Hour)}}
	}
	db, err := d.open(true)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.commitBatch(db, batch, nil); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := d.db.QueryRow("SELECT count(*) FROM bodies").Scan(&rows); err != nil || rows != 4 {
		t.Fatalf("body rows = %d, want 4: %v", rows, err)
	}

	// Oversized incompressible entry must not be written.
	huge := make([]byte, 4096)
	for i := range huge {
		huge[i] = byte(i*31 + i/7)
	}
	hugeDig := cacheDigest("https://api.example/3/movie/huge")

	if err := d.commitBatch(db, map[int]diskWrite{d.slot(hugeDig): {
		digest: hugeDig,
		entry:  cacheEntry{body: huge, expires: now.Add(time.Hour)},
	}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.get(hugeDig); ok {
		t.Fatal("oversized entry should not be cached on disk")
	}
}

func TestDiskCacheIgnoresCorruptAndAncientEntries(t *testing.T) {
	var sawIfNoneMatch atomic.Bool
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			sawIfNoneMatch.Store(true)
		}
		if hits.Add(1) == 1 {
			w.Header().Set("ETag", `"ancient"`)
			fmt.Fprint(w, `{"id":550,"title":"Old"}`)
			return
		}
		fmt.Fprint(w, `{"id":550,"title":"Fjord Harbor"}`)
	}))
	defer srv.Close()

	dir := t.TempDir()
	ctx := context.Background()

	// Seed an entry expired beyond staleRetention.
	stale := testClient(t, srv, "k", WithCacheDir(dir), WithCacheTTL(-staleRetention-time.Hour))
	if _, err := stale.MovieDetails(ctx, 550); err != nil {
		t.Fatal(err)
	}
	stale.Close()

	c1 := testClient(t, srv, "k", WithCacheDir(dir), WithCacheTTL(time.Hour))
	got, err := c1.MovieDetails(ctx, 550)
	if err != nil {
		t.Fatalf("MovieDetails after ancient entry: %v", err)
	}
	if got.Title != "Fjord Harbor" || sawIfNoneMatch.Load() {
		t.Fatalf("ancient entry should not be revalidated: title=%q inm=%v", got.Title, sawIfNoneMatch.Load())
	}

	// Corrupt the database and verify a fresh client falls back and rebuilds.
	c1.Close()
	if err := os.WriteFile(filepath.Join(dir, diskCacheFilename), []byte("not-sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	c2 := testClient(t, srv, "k", WithCacheDir(dir), WithCacheTTL(time.Hour))
	got2, err := c2.MovieDetails(ctx, 550)
	if err != nil || got2.Title != "Fjord Harbor" {
		t.Fatalf("MovieDetails after corrupt file: %+v %v", got2, err)
	}
	c2.Close()
	restarted := testClient(t, srv, "k", WithCacheDir(dir), WithCacheTTL(time.Hour))
	srv.Close()
	if _, err := restarted.MovieDetails(ctx, 550); err != nil {
		t.Fatalf("database was not rebuilt after corruption: %v", err)
	}
}

func TestLegacyDiskCacheIsDroppedWithoutCreatingDatabase(t *testing.T) {
	dir := t.TempDir()
	shards := []string{filepath.Join(dir, "00"), filepath.Join(dir, "07")}
	for _, shard := range shards {
		if err := os.Mkdir(shard, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"ff.json.gz", ".ff.json.gz.123.tmp"} {
			if err := os.WriteFile(filepath.Join(shard, name), []byte("legacy"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	d := newDiskCache(dir, 0, 0)
	started := make(chan struct{})
	allow := make(chan struct{})
	dropped := make(chan struct{})
	finish := make(chan struct{})
	allowOnce := sync.OnceFunc(func() { close(allow) })
	finishOnce := sync.OnceFunc(func() { close(finish) })
	d.testLegacyHook = func(drop func()) {
		close(started)
		<-allow
		drop()
		close(dropped)
		<-finish
	}
	defer func() {
		allowOnce()
		finishOnce()
		d.close()
	}()
	for _, shard := range shards {
		if _, err := os.Stat(shard); err != nil {
			t.Fatalf("startup touched legacy shard %s before first cache use: %v", shard, err)
		}
	}
	select {
	case <-started:
		t.Fatal("startup started legacy cleanup before first cache use")
	default:
	}
	if _, ok := d.get(cacheDigest("https://api.example/3/movie/1")); ok {
		t.Fatal("empty cache unexpectedly returned a response")
	}
	<-started
	for _, shard := range shards {
		if _, err := os.Stat(shard); err != nil {
			t.Fatalf("first get waited for legacy shard %s removal: %v", shard, err)
		}
	}
	allowOnce()
	<-dropped
	closed := make(chan struct{})
	go func() {
		d.close()
		close(closed)
	}()
	<-d.stopping
	select {
	case <-closed:
		t.Fatal("close returned before legacy cleanup finished")
	default:
	}
	finishOnce()
	<-closed
	for _, path := range append(shards, filepath.Join(dir, diskCacheFilename)) {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stat %s: got %v, want not found", path, err)
		}
	}
}

func TestBulkCatalogueResponseDoesNotFillDiskCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"id":550,"title":"Fjord Harbor","images":{"backdrops":[]}}`)
	}))
	defer srv.Close()
	dir := t.TempDir()
	c := testClient(t, srv, "key", WithCacheDir(dir), WithCacheTTL(time.Hour))
	if _, err := c.MovieDetails(Background(context.Background()), 550); err != nil {
		t.Fatal(err)
	}
	c.Close()
	if _, err := os.Stat(filepath.Join(dir, diskCacheFilename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bulk request created the disk cache: %v", err)
	}
}

func TestDiskCacheRenewsExpiredSeedWithoutRewritingBody(t *testing.T) {
	d := newDiskCache(t.TempDir(), 0, 0)
	defer d.close()
	digest := cacheDigest("https://api.example/3/movie/550/images")
	slot := d.slot(digest)
	body := []byte(`{"backdrops":[]}`)
	d.writeBatch(map[int]diskWrite{slot: {digest: digest, seed: true, entry: cacheEntry{
		body: body, expires: time.Now().Add(-time.Hour),
	}}})
	if d.db == nil {
		t.Fatal("cache database was not opened")
	}
	if _, err := d.db.Exec(`CREATE TRIGGER preserve_seed_body BEFORE UPDATE ON bodies
		BEGIN SELECT RAISE(ABORT, 'body was rewritten'); END`); err != nil {
		t.Fatal(err)
	}
	db := d.db
	d.writeBatch(map[int]diskWrite{slot: {digest: digest, seed: true, entry: cacheEntry{
		body: body, expires: time.Now().Add(time.Hour),
	}}})
	got, ok := d.get(digest)
	if !ok || !bytes.Equal(got.body, body) || d.db != db {
		t.Fatal("expired seed was not renewed in place")
	}
}

func TestDiskCacheRebuildsAfterNonTransientReadError(t *testing.T) {
	d := newDiskCache(t.TempDir(), 0, 0)
	defer d.close()
	digest := cacheDigest("https://api.example/3/movie/550")
	batch := map[int]diskWrite{d.slot(digest): {digest: digest, entry: cacheEntry{
		body: []byte(`{"id":550}`), expires: time.Now().Add(time.Hour),
	}}}
	d.writeBatch(batch)
	if d.db == nil {
		t.Fatal("cache database was not opened")
	}
	// A broken schema returns SQLITE_ERROR and is just as disposable as
	// a database that SQLite can't open.
	if _, err := d.db.Exec("DROP TABLE bodies"); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.get(digest); ok || !d.rebuild.Load() {
		t.Fatal("read did not mark the broken database for rebuild")
	}
	d.writeBatch(batch)
	if _, ok := d.get(digest); !ok {
		t.Fatal("write did not rebuild the broken database")
	}
}
