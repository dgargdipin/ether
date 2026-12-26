package segcache_test

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/store"
)

type mediaNode struct {
	seg   *segcache.Cache
	files *blobcache.Cache
	games *blobcache.Namespace
}

func startMediaNode(t *testing.T, dir string, db *sql.DB, id string) mediaNode {
	t.Helper()
	return startTimedNode(t, dir, db, id, time.Now)
}

func startTimedNode(t *testing.T, dir string, db *sql.DB, id string, fileClock func() time.Time) mediaNode {
	t.Helper()
	var seg *segcache.Cache
	var err error
	if db == nil {
		seg, err = segcache.Open(dir, 1000, nil)
	} else {
		seg, err = segcache.OpenShared(dir, 1000, db, id, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { seg.Close() })
	files, err := blobcache.Open(filepath.Join(dir, "plugin-files"), blobcache.Options{Now: fileClock, Unified: true, Shared: db != nil, SweepPeriod: -1, PoolCapacity: seg.MediaFileCapacity, PrepareFileRoom: seg.PrepareFileRoom, MakeFileRoom: seg.MakeFileRoom, CheckVolume: seg.CheckVolume})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { seg.SetFilePool(nil); files.Close() })
	seg.SetFilePool(files)
	return mediaNode{seg, files, files.Namespace("games", blobcache.Quota{})}
}

func TestMediaPoolMixedAdmission(t *testing.T) {
	for _, mode := range []string{"local", "shared"} {
		t.Run(mode, func(t *testing.T) {
			var db *sql.DB
			if mode == "shared" {
				var err error
				db, err = store.OpenMemory(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
			}
			dir := t.TempDir()
			a := startMediaNode(t, dir, db, "a")
			b := a
			if db != nil {
				b = startMediaNode(t, dir, db, "b")
			}
			if err := a.seg.Put("movie", 0, make([]byte, 500)); err != nil {
				t.Fatal(err)
			}
			payload := bytes.Repeat([]byte{0xA5}, 700)
			ref, err := b.games.Put(context.Background(), "disc.iso", bytes.NewReader(payload), int64(len(payload)))
			if err != nil {
				t.Fatal(err)
			}
			if a.seg.Has("movie", 0) {
				t.Fatal("eligible segments remained above budget")
			}
			game, err := a.games.Open(ref)
			if err != nil {
				t.Fatal(err)
			}
			defer game.Close()
			if u, budget := a.seg.Usage(); u != 700 || budget != 1000 {
				t.Fatalf("usage %d/%d", u, budget)
			}
			if err := b.seg.Put("too-large-with-reader", 0, make([]byte, 500)); err == nil {
				t.Fatal("active disc reader lost its protection")
			}
			b.games.Purge()
			if _, ok := b.games.LookupKey("disc.iso"); !ok {
				t.Fatal("clear removed a file during a read")
			}
			got, err := io.ReadAll(game)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("peer disc read: %v", err)
			}
			game.Close()
			if err := a.seg.Put("movie2", 0, make([]byte, 500)); err != nil {
				t.Fatal(err)
			}
			if _, ok := b.games.LookupKey("disc.iso"); ok {
				t.Fatal("idle disc was not evicted")
			}
			if err := a.seg.Pin("movie2", "owner"); err != nil {
				t.Fatal(err)
			}
			p, err := b.games.OpenPartial(context.Background(), "next-disc")
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			if err := p.Reserve(context.Background(), 600); err == nil {
				t.Fatal("pinned segments lost budget protection")
			}
			if err := p.Reserve(context.Background(), 400); err != nil {
				t.Fatal(err)
			}
			if err := a.seg.Put("late", 0, make([]byte, 200)); err == nil {
				t.Fatal("segment spent outstanding file reservation")
			}
			if !a.seg.Has("movie2", 0) {
				t.Fatal("pinned movie disappeared")
			}
		})
	}
}

// The volume floor can impose a tighter bound than the configured budget.
// A pinned playback release survives while an idle library file yields space.
func TestMediaPoolVolumeFloor(t *testing.T) {
	node := startMediaNode(t, t.TempDir(), nil, "a")
	var free atomic.Int64
	free.Store(1250)
	node.seg.SetDiskUsage(func() (int64, int64, error) { return 10000, free.Load(), nil })
	if err := node.seg.Pin("playing", "session"); err != nil {
		t.Fatal(err)
	}
	if err := node.seg.Put("playing", 0, make([]byte, 200)); err != nil {
		t.Fatal(err)
	}
	_, err := node.games.Put(context.Background(), "disc", bytes.NewReader(make([]byte, 300)), 300)
	if err != nil {
		t.Fatal(err)
	}
	free.Store(550)
	if err := node.seg.Put("next", 0, make([]byte, 250)); err != nil {
		t.Fatal(err)
	}
	if _, ok := node.games.LookupKey("disc"); ok {
		t.Fatal("free space floor did not reclaim idle library file")
	}
	if err := node.seg.ClearUnpinned("playing"); err == nil {
		t.Fatal("clear removed a pinned release")
	}
	if !node.seg.Has("playing", 0) {
		t.Fatal("space pressure displaced a pinned release")
	}
}

func TestMediaPoolConcurrentStoreAdmissions(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	dir := t.TempDir()
	a := startMediaNode(t, dir, db, "a")
	b := startMediaNode(t, dir, db, "b")
	if err := a.seg.Pin("playing", "session"); err != nil {
		t.Fatal(err)
	}
	partial, err := b.games.OpenPartial(ctx, "fetching")
	if err != nil {
		t.Fatal(err)
	}
	defer partial.Close()

	start := make(chan struct{})
	segment, file := make(chan error, 1), make(chan error, 1)
	go func() { <-start; segment <- a.seg.Put("playing", 0, make([]byte, 600)) }()
	go func() { <-start; file <- partial.Reserve(ctx, 600) }()
	close(start)
	segmentErr, fileErr := <-segment, <-file
	if (segmentErr == nil) == (fileErr == nil) {
		t.Fatalf("one of two claims must fit: segment=%v file=%v", segmentErr, fileErr)
	}
}

func TestMediaPoolAccountsForSegmentsOnRestart(t *testing.T) {
	dir := t.TempDir()
	old, err := segcache.Open(dir, 1000, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Pin("pinned", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := old.Put("pinned", 0, make([]byte, 700)); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	node := startMediaNode(t, dir, nil, "a")
	// Playback can discover pinned segments before the startup scan reaches them.
	if !node.seg.Has("pinned", 0) {
		t.Fatal("pinned segment missing after restart")
	}
	_, err = node.games.Put(context.Background(), "disc", bytes.NewReader(make([]byte, 500)), 500)
	if err == nil {
		t.Fatal("known pinned segments were omitted from admission")
	}
	if err := node.seg.Put("too-large", 0, make([]byte, 500)); err == nil {
		t.Fatal("segment claimed bytes held before restart")
	}
	if used, _ := node.seg.Usage(); used != 700 {
		t.Fatalf("usage after restart %d, want 700", used)
	}
}

func TestMediaPoolEvictsOldestAcrossStores(t *testing.T) {
	for _, backend := range []string{"local", "shared"} {
		for _, first := range []string{"file", "segment"} {
			for _, pressure := range []string{"segment admission", "file admission", "smaller budget", "volume floor"} {
				t.Run(backend+"/"+first+"/"+pressure, func(t *testing.T) {
					var db *sql.DB
					if backend == "shared" {
						var err error
						db, err = store.OpenMemory(context.Background())
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { db.Close() })
					}
					dir := t.TempDir()
					at := time.Now().Add(time.Hour)
					if first == "file" {
						at = at.Add(-2 * time.Hour)
					}
					clock := func() time.Time { return at }
					a := startTimedNode(t, dir, db, "a", clock)
					b := a
					if db != nil {
						b = startTimedNode(t, dir, db, "b", clock)
					}
					putFile := func(name string, size int) {
						t.Helper()
						if _, err := a.games.Put(context.Background(), name, bytes.NewReader(make([]byte, size)), int64(size)); err != nil {
							t.Fatal(err)
						}
					}
					putFile("disc", 350)
					if err := a.seg.Put("release", 0, make([]byte, 350)); err != nil {
						t.Fatal(err)
					}
					switch pressure {
					case "segment admission":
						if err := b.seg.Put("new stream", 0, make([]byte, 450)); err != nil {
							t.Fatal(err)
						}
					case "file admission":
						putFile("new disc", 450)
					case "smaller budget":
						b.seg.SetBudget(500)
					case "volume floor":
						b.seg.SetDiskUsage(func() (int64, int64, error) { return 10000, 300, nil })
					}
					_, discRemains := a.games.LookupKey("disc")
					streamRemains := a.seg.Has("release", 0)
					if discRemains != (first == "segment") || streamRemains != (first == "file") {
						t.Fatalf("oldest %s: retained disc=%v, stream=%v", first, discRemains, streamRemains)
					}
				})
			}
		}
	}
}

func TestMediaPoolAdaptiveReplaySurvivesNewerIdleFile(t *testing.T) {
	for _, backend := range []string{"local", "shared"} {
		t.Run(backend, func(t *testing.T) {
			var db *sql.DB
			if backend == "shared" {
				var err error
				db, err = store.OpenMemory(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
			}
			node := startTimedNode(t, t.TempDir(), db, "a", func() time.Time { return time.Now().Add(time.Hour) })
			node.seg.SetPolicy(segcache.Policy{Mode: "adaptive", ReplayBoost: 2 * time.Hour})
			if err := node.seg.Put("replay", 0, make([]byte, 400)); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				node.seg.RecordPlay("replay", "Film", 400)
			}
			if _, err := node.games.Put(context.Background(), "disc", bytes.NewReader(make([]byte, 400)), 400); err != nil {
				t.Fatal(err)
			}
			if err := node.seg.Put("another", 0, make([]byte, 300)); err != nil {
				t.Fatal(err)
			}
			if !node.seg.Has("replay", 0) {
				t.Fatal("adaptive replay preference was lost under mixed pressure")
			}
			if _, ok := node.games.LookupKey("disc"); ok {
				t.Fatal("idle disc retained ahead of replay")
			}
		})
	}
}

func TestMediaPoolCallbackCanReadUsage(t *testing.T) {
	node := startMediaNode(t, t.TempDir(), nil, "a")
	node.seg.SetDiskUsage(func() (int64, int64, error) {
		used, _ := node.seg.Usage()
		return 10000, 2000 - used, nil
	})
	if _, err := node.games.Put(context.Background(), "disc", bytes.NewReader(make([]byte, 700)), 700); err != nil {
		t.Fatal(err)
	}
	if err := node.seg.Put("stream", 0, make([]byte, 500)); err != nil {
		t.Fatal(err)
	}
	if used, _ := node.seg.Usage(); used != 500 {
		t.Fatalf("usage %d", used)
	}
}

func TestMediaPoolSharedSubsecondOrdering(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	base := time.Now().Truncate(time.Second)
	node := startTimedNode(t, t.TempDir(), db, "a", func() time.Time { return base.Add(50 * time.Millisecond) })
	if err := node.seg.Put("stream", 0, make([]byte, 350)); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, "UPDATE segcache_segments SET touched=?,touched_nanos=? WHERE release_id='stream'", base.Unix(), 90000000); err != nil {
		t.Fatal(err)
	}
	if _, err = node.games.Put(ctx, "disc", bytes.NewReader(make([]byte, 350)), 350); err != nil {
		t.Fatal(err)
	}
	node.seg.SetBudget(500)
	if !node.seg.Has("stream", 0) {
		t.Fatal("a newer segment was rounded below the disc's last-use timestamp")
	}
}
