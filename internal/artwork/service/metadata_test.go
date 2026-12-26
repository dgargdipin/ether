package service

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/store"
)

// getObserved is a client's image load followed by a listing that reads the
// image's metadata: Observe starts hashing, Get only reads.
func getObserved(q *MetadataQueue, ctx context.Context, req frontend.ArtworkRequest, img frontend.Image) frontend.Image {
	if !frontend.StoredArtwork(ctx) {
		q.Observe(ctx, req, img)
	}
	return q.Get(ctx, req, img)
}

// A listing reads stored metadata and never starts hashing an image no
// client has loaded.
func TestArtworkMetadataListingHashesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := store.OpenTest(t)
	var calls atomic.Int32
	active := func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil }
	q := NewMetadataQueue(ctx, db, active, func(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
		calls.Add(1)
		return nil, "", core.ErrNotAvailable
	})
	req := frontend.ArtworkRequest{Viewer: &core.User{ID: 1}, Item: core.MovieKey(1)}
	ref := frontend.Image{Kind: "poster", Path: "opaque", Tag: "v1"}
	budget := frontend.WithSynchronousArtworkMetadata(ctx, 50*time.Millisecond)
	for i := 0; i < 3; i++ {
		if got := q.Get(budget, req, ref); got.BlurHash != "" {
			t.Fatalf("listing fabricated metadata: %+v", got)
		}
	}
	q.mu.Lock()
	pending := len(q.pending)
	q.mu.Unlock()
	if pending != 0 || calls.Load() != 0 {
		t.Fatalf("listing queued %d hashes and read %d images", pending, calls.Load())
	}
}

func TestArtworkMetadataQueuedAndPersisted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := store.OpenTest(t)
	img := image.NewNRGBA(image.Rect(0, 0, 8, 6))
	for y := 0; y < 6; y++ {
		for x := 0; x < 8; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 255, A: 255})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	active := func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil }
	q := NewMetadataQueue(ctx, db, active, func(_ context.Context, _ frontend.ArtworkRequest, _ frontend.Image, _ frontend.ArtworkTransform) ([]byte, string, error) {
		calls.Add(1)
		close(started)
		<-release
		return encoded.Bytes(), "image/png", nil
	})
	req := frontend.ArtworkRequest{Viewer: &core.User{ID: 1}, Item: core.MovieKey(1)}
	ref := frontend.Image{Kind: "poster", Path: "opaque", Tag: "v1"}
	key := artworkMetadataKey(req, ref)
	if _, err := db.ExecContext(ctx, `INSERT INTO artwork_image_metadata_claims(image_key,token,expires_at) VALUES(?,?,?)`, key, "legacy", time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	got := getObserved(q, ctx, req, ref)
	if got.Width != 0 || got.BlurHash != "" || got.ThumbHash != "" {
		t.Fatalf("cold read fabricated metadata: %+v", got)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start")
	}
	for i := 0; i < 5; i++ {
		getObserved(q, ctx, req, ref)
	}
	if calls.Load() != 1 {
		t.Fatalf("duplicate jobs: %d", calls.Load())
	}
	close(release)
	deadline := time.After(2 * time.Second)
	for {
		got = getObserved(q, ctx, req, ref)
		if got.BlurHash != "" {
			break
		}
		select {
		case <-deadline:
			t.Fatal("metadata not persisted")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if got.Width != 8 || got.Height != 6 || len(got.BlurHash) != 28 || got.ThumbHash == "" {
		t.Fatalf("wrong metadata: %+v", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("duplicate jobs after publication: %d", calls.Load())
	}
	var token string
	if err := db.QueryRowContext(ctx, `SELECT token FROM artwork_image_metadata_claims WHERE image_key=?`, key).Scan(&token); err != nil || token != "legacy" {
		t.Fatalf("legacy claim changed: %q, %v", token, err)
	}
	q2 := NewMetadataQueue(ctx, db, active, func(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
		t.Error("cached metadata fetched again")
		return nil, "", core.ErrNotAvailable
	})
	// A new node loads the persisted metadata in its worker, without any
	// request-path DB call or source fetch.
	for {
		again := getObserved(q2, ctx, req, ref)
		if again.BlurHash != "" {
			if again != got {
				t.Fatalf("persisted mismatch: %+v", again)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("persisted metadata not loaded")
		case <-time.After(5 * time.Millisecond):
		}
	}
	changed := ref
	changed.Tag = "v2"
	if artworkMetadataKey(req, ref) == artworkMetadataKey(req, changed) {
		t.Fatal("version did not change metadata identity")
	}
	otherViewer := req
	otherViewer.Viewer = &core.User{ID: 2}
	otherItem := req
	otherItem.Item = core.MovieKey(2)
	channel := req
	channel.Item = 0
	channel.Channel = "different-channel"
	otherDevice := req
	otherDevice.Device.ID = "tablet"
	otherDevice.Device.Language = "fr"
	base := artworkMetadataKey(req, ref)
	for _, scoped := range []frontend.ArtworkRequest{otherViewer, otherItem, channel} {
		if artworkMetadataKey(scoped, ref) == base {
			t.Fatal("metadata identity lost viewer, item or channel scope")
		}
	}
	if artworkMetadataKey(otherDevice, ref) != base {
		t.Fatal("identical descriptor was not shared across devices")
	}
	if shared := getObserved(q2, ctx, otherDevice, ref); shared != got {
		t.Fatalf("cross-device metadata was not reused: %+v", shared)
	}
}

func TestArtworkMetadataBoundsAndViewerRevalidation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := store.OpenTest(t)
	q := NewMetadataQueue(ctx, db, func(context.Context, int64) (*core.User, error) { return nil, core.ErrUnauthorized }, func(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
		t.Fatal("inactive viewer fetched")
		return nil, "", nil
	})
	req := frontend.ArtworkRequest{Viewer: &core.User{ID: 3}}
	ref := frontend.Image{Kind: "poster", Path: "bounds"}
	getObserved(q, ctx, req, ref)
	waitMetadata(t, q)
	var oversized bytes.Buffer
	if err := png.Encode(&oversized, image.NewNRGBA(image.Rect(0, 0, 4001, 1))); err != nil {
		t.Fatal(err)
	}
	q2 := NewMetadataQueue(ctx, db, func(_ context.Context, id int64) (*core.User, error) {
		return &core.User{ID: id}, nil
	}, func(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
		return oversized.Bytes(), "image/png", nil
	})
	getObserved(q2, ctx, req, ref)
	waitMetadata(t, q2)
	retry, err := q2.loadRetry(ctx, artworkMetadataKey(req, ref))
	if err != nil || retry.failures != 1 {
		t.Fatalf("oversized dimensions did not record a failure: %+v, %v", retry, err)
	}
}

func TestArtworkMetadataRequestDoesNotWaitForDatabase(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := store.OpenTest(t)
	// Keep SQLite's sole connection occupied. The background worker may wait,
	// but request-time metadata lookup must not touch the database.
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	q := NewMetadataQueue(ctx, db, func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil }, func(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
		return nil, "", core.ErrNotAvailable
	})
	done := make(chan frontend.Image, 1)
	go func() {
		done <- getObserved(q, ctx, frontend.ArtworkRequest{Viewer: &core.User{ID: 1}, Item: core.MovieKey(1)}, frontend.Image{Kind: "poster", Path: "opaque"})
	}()
	select {
	case got := <-done:
		if got.BlurHash != "" {
			t.Fatalf("cold metadata: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request waited on database")
	}
}

func waitMetadata(t *testing.T, q *MetadataQueue) {
	t.Helper()
	ctx, cancel := context.WithTimeout(q.ctx, 5*time.Second)
	defer cancel()
	if err := q.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestArtworkMetadataPersistsBackoffAfterEvictionAndRestart(t *testing.T) {
	db := store.OpenTest(t)
	statsCtx, stats := store.WithQueryStats(context.Background())
	ctx, cancel := context.WithCancel(statsCtx)
	active := func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil }
	var calls atomic.Int32
	read := func(ctx context.Context, _ frontend.ArtworkRequest, img frontend.Image, _ frontend.ArtworkTransform) ([]byte, string, error) {
		calls.Add(1)
		switch img.Path {
		case "no-store":
			kitimages.MarkNoStore(ctx)
			return nil, "", nil
		case "404":
			return nil, "", ErrRemoteImageNotFound
		default:
			return nil, "", errors.New("temporary read failure")
		}
	}
	q := NewMetadataQueue(ctx, db, active, read)
	t.Cleanup(func() { cancel(); q.Wait() })
	q.mu.Lock()
	q.retry = lru.New(lru.Options[string, artworkMetadataRetry]{MaxEntries: 1})
	q.mu.Unlock()
	req := frontend.ArtworkRequest{Viewer: &core.User{ID: 1}, Item: core.MovieKey(1)}
	temporary := frontend.Image{Kind: "poster", Path: "no-store"}
	missing := frontend.Image{Kind: "poster", Path: "404"}
	outage := frontend.Image{Kind: "poster", Path: "outage"}
	for _, ref := range []frontend.Image{temporary, missing, outage} {
		getObserved(q, ctx, req, ref)
		waitMetadata(t, q)
	}
	before := stats.WriteTransactions()
	getObserved(q, ctx, req, temporary)
	waitMetadata(t, q)
	if got := calls.Load(); got != 3 {
		t.Fatalf("evicted failure fetched again: %d total reads", got)
	}
	if got := stats.WriteTransactions(); got != before {
		t.Fatalf("browse during backoff began %d write transactions", got-before)
	}
	key := artworkMetadataKey(req, temporary)
	initial, err := q.loadRetry(ctx, key)
	if err != nil || initial.failures != 1 || initial.until < time.Now().Add(50*time.Second).Unix() {
		t.Fatalf("no-store retry = %+v, %v", initial, err)
	}
	permanent, err := q.loadRetry(ctx, artworkMetadataKey(req, missing))
	if err != nil || permanent.until < time.Now().Add(55*time.Minute).Unix() {
		t.Fatalf("missing image retry = %+v, %v", permanent, err)
	}
	cancel()
	q.Wait()

	ctx2, cancel2 := context.WithCancel(context.Background())
	q2 := NewMetadataQueue(ctx2, db, active, read)
	t.Cleanup(func() { cancel2(); q2.Wait() })
	getObserved(q2, ctx2, req, outage)
	waitMetadata(t, q2)
	if got := calls.Load(); got != 3 {
		t.Fatalf("restart retried early: %d total reads", got)
	}
	if _, err := db.ExecContext(ctx2, `UPDATE artwork_image_metadata_retry SET retry_at=0 WHERE image_key=?`, key); err != nil {
		t.Fatal(err)
	}
	getObserved(q2, ctx2, req, temporary)
	waitMetadata(t, q2)
	retry, err := q2.loadRetry(ctx2, key)
	if err != nil || calls.Load() != 4 || retry.failures != 2 || retry.until < time.Now().Add(110*time.Second).Unix() {
		t.Fatalf("retry did not double: %+v, %v, %d reads", retry, err, calls.Load())
	}
	cancel2()
	q2.Wait()
	if _, err := db.Exec(`UPDATE artwork_image_metadata_retry SET retry_at=0 WHERE image_key=?`, key); err != nil {
		t.Fatal(err)
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 8, 6))); err != nil {
		t.Fatal(err)
	}
	ctx3, cancel3 := context.WithCancel(context.Background())
	q3 := NewMetadataQueue(ctx3, db, active, func(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
		return encoded.Bytes(), "image/png", nil
	})
	t.Cleanup(func() { cancel3(); q3.Wait() })
	getObserved(q3, ctx3, req, temporary)
	waitMetadata(t, q3)
	if img := q3.Get(ctx3, req, temporary); img.Width != 8 || img.ThumbHash == "" {
		t.Fatalf("recovered artwork missing metadata: %+v", img)
	}
	if retry, err := q3.loadRetry(ctx3, key); err != nil || retry != (artworkMetadataRetry{}) {
		t.Fatalf("successful retry left failure state: %+v, %v", retry, err)
	}
}

func TestArtworkMetadataWritesResultsInOneTransaction(t *testing.T) {
	db := store.OpenTest(t)
	ctx, stats := store.WithQueryStats(context.Background())
	q := &MetadataQueue{db: db}
	now := time.Now().Unix()
	batch := []artworkMetadataResult{
		{key: "missing", retry: artworkMetadataRetry{until: now + 60, failures: 1}},
		{key: "found", metadata: artworkMetadata{width: 8, height: 6, blurhash: "b", thumbhash: "t", usedAt: now}},
	}
	if err := q.persistResults(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if got := stats.WriteTransactions(); got != 1 {
		t.Fatalf("persisted %d results in %d write transactions, want 1", len(batch), got)
	}
}

func TestArtworkMetadataUpgradesExistingBlurHash(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := store.OpenTest(t)
	img := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	img.SetNRGBA(0, 0, color.NRGBA{R: 255, A: 255})
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	req := frontend.ArtworkRequest{Viewer: &core.User{ID: 1}, Item: core.MovieKey(1)}
	ref := frontend.Image{Kind: "poster", Path: "opaque", Tag: "v1"}
	key := artworkMetadataKey(req, ref)
	if _, err := db.ExecContext(ctx, `INSERT INTO artwork_image_metadata(image_key,width,height,blurhash) VALUES(?,?,?,?)`, key, 1, 1, "existing-blur"); err != nil {
		t.Fatal(err)
	}
	q := NewMetadataQueue(ctx, db, func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil }, func(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
		return encoded.Bytes(), "image/png", nil
	})
	getObserved(q, ctx, req, ref)
	waitMetadata(t, q)
	metadata, err := q.load(ctx, key)
	if err != nil || len(metadata.blurhash) != 28 || metadata.thumbhash != "1fsrB38I9wiIh4hwj3CI+AiIgIAICIgA" {
		t.Fatalf("upgrade did not refresh both hashes: %+v %v", metadata, err)
	}
}

func TestArtworkMetadataKeepsExistingBlurHashWhenUpgradeFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := store.OpenTest(t)
	req := frontend.ArtworkRequest{Viewer: &core.User{ID: 1}, Item: core.MovieKey(1)}
	ref := frontend.Image{Kind: "poster", Path: "opaque", Tag: "v1"}
	key := artworkMetadataKey(req, ref)
	if _, err := db.ExecContext(ctx, `INSERT INTO artwork_image_metadata(image_key,width,height,blurhash) VALUES(?,?,?,?)`, key, 8, 6, "existing-blur"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	q := NewMetadataQueue(ctx, db, func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil }, func(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
		calls++
		return nil, "", core.ErrNotAvailable
	})
	getObserved(q, ctx, req, ref)
	waitMetadata(t, q)
	if calls != 1 {
		t.Fatalf("upgrade fetched %d times, want 1", calls)
	}
	got, err := q.load(ctx, key)
	if err != nil {
		t.Fatalf("load after failed upgrade: %v", err)
	}
	if got.blurhash != "existing-blur" || got.width != 8 || got.height != 6 || got.thumbhash != "" {
		t.Fatalf("failed upgrade changed the stored row: %+v", got)
	}
}

func TestArtworkMetadataDoesNotBlockWithoutADeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := store.OpenTest(t)
	started := make(chan struct{})
	release := make(chan struct{})
	q := NewMetadataQueue(ctx, db, func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil }, func(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
		close(started)
		<-release
		return nil, "", core.ErrNotAvailable
	})
	req := frontend.ArtworkRequest{Viewer: &core.User{ID: 1}, Item: core.MovieKey(1)}
	got := getObserved(q, ctx, req, frontend.Image{Kind: frontend.ImagePerson, Path: "portrait", Subject: "tmdb:1"})
	if got.BlurHash != "" || got.ThumbHash != "" {
		t.Fatalf("person image waited on hashing: %+v", got)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("hash was not queued")
	}
	close(release)
}

// The page waits for a hash that is under way, on a clock that stands still while
// anything computes: how fast the machine is does not decide.
func TestArtworkMetadataHashesInsideTheRequestBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		db := store.OpenTest(t)
		img := image.NewNRGBA(image.Rect(0, 0, 8, 6))
		for y := 0; y < 6; y++ {
			for x := 0; x < 8; x++ {
				img.SetNRGBA(x, y, color.NRGBA{R: 255, A: 255})
			}
		}
		var encoded bytes.Buffer
		if err := png.Encode(&encoded, img); err != nil {
			t.Fatal(err)
		}
		q := NewMetadataQueue(ctx, db, func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil }, func(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
			return encoded.Bytes(), "image/png", nil
		})
		req := frontend.ArtworkRequest{Viewer: &core.User{ID: 1}, Item: core.MovieKey(1)}
		ref := frontend.Image{Kind: "poster", Path: "opaque", Tag: "v1"}
		budget := frontend.WithSynchronousArtworkMetadata(ctx, time.Second)
		got := getObserved(q, budget, req, ref)
		if got.Width != 8 || got.Height != 6 || len(got.BlurHash) != 28 || got.ThumbHash == "" {
			t.Fatalf("request budget did not hash the poster: %+v", got)
		}
	})
}

// A row in use is touched (at most daily) and survives the prune; a row
// unused past the retention is removed.
func TestArtworkMetadataPruneKeepsRowsInUse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := store.OpenTest(t)
	req := frontend.ArtworkRequest{Viewer: &core.User{ID: 1}, Item: core.MovieKey(1)}
	used, unused := frontend.Image{Kind: "poster", Path: "opaque", Tag: "v2"}, frontend.Image{Kind: "poster", Path: "opaque", Tag: "v1"}
	stale := time.Now().Add(-100 * 24 * time.Hour).Unix()
	for _, ref := range []frontend.Image{used, unused} {
		if _, err := db.ExecContext(ctx, `INSERT INTO artwork_image_metadata(image_key,width,height,blurhash,thumbhash,used_at) VALUES(?,8,6,'b','t',?)`, artworkMetadataKey(req, ref), stale); err != nil {
			t.Fatal(err)
		}
	}
	q := NewMetadataQueue(ctx, db, func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil }, func(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
		return nil, "", core.ErrNotAvailable
	})
	if got := getObserved(q, ctx, req, used); got.ThumbHash != "t" {
		t.Fatalf("stored metadata was not joined: %+v", got)
	}
	deadline := time.After(2 * time.Second)
	for {
		var at int64
		if err := db.QueryRowContext(ctx, `SELECT used_at FROM artwork_image_metadata WHERE image_key=?`, artworkMetadataKey(req, used)).Scan(&at); err != nil {
			t.Fatal(err)
		}
		if at > stale {
			break
		}
		select {
		case <-deadline:
			t.Fatal("used row was not touched")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if n, err := (&Source{meta: q}).Prune(ctx); err != nil || n != 1 {
		t.Fatalf("pruned %d: %v", n, err)
	}
	if _, err := q.load(ctx, artworkMetadataKey(req, used)); err != nil {
		t.Fatalf("row in use was pruned: %v", err)
	}
}
