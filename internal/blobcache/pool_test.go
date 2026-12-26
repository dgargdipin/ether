package blobcache

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/segcache"
)

func sharedFileStore(t *testing.T, dir string, limit int64) *Cache {
	t.Helper()
	c, err := Open(dir, Options{Shared: true, SweepPeriod: -1, PoolCapacity: func() int64 { return limit }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestSharedWholeFilesAcrossNodesAndRestart(t *testing.T) {
	dir := t.TempDir()
	a, b := sharedFileStore(t, dir, 1<<30), sharedFileStore(t, dir, 1<<30)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		key := fmt.Sprintf("disc%d.iso", i)
		node := []*Cache{a, b}[i%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			ns := node.Namespace("games", Quota{})
			if _, err := ns.Put(ctx, key, strings.NewReader(key), int64(len(key))); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	for _, c := range []*Cache{a, b} {
		if n := len(c.Files()); n != 12 {
			t.Fatalf("%d published discs, want 12", n)
		}
	}
	nsA := a.Namespace("games", Quota{})
	ref, ok := nsA.LookupKey("disc5.iso")
	if !ok {
		t.Fatal("missing remote publication")
	}
	if err := nsA.AddAliases(ref, []string{"playable"}); err != nil {
		t.Fatal(err)
	}
	open, err := b.Namespace("games", Quota{}).OpenByKey("playable")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.EvictFile("games", ref); !errors.Is(err, ErrFileInUse) {
		t.Fatalf("eviction of remote open = %v", err)
	}
	if freed, err := a.ClearFiles(); !errors.Is(err, ErrFileInUse) || freed == 0 {
		t.Fatalf("clear = %d %v", freed, err)
	}
	if len(b.Files()) != 1 {
		t.Fatal("clear did not retain exactly the leased file")
	}
	open.Close()
	a.Close()
	b.Close()
	c := sharedFileStore(t, dir, 1<<30)
	src, err := c.Namespace("games", Quota{}).OpenByKey("playable")
	if err != nil {
		t.Fatal(err)
	}
	buf, err := io.ReadAll(src)
	if err != nil || string(buf) != "disc5.iso" {
		t.Fatalf("offline read %q %v", buf, err)
	}
	src.Close()
	if size, err := c.EvictFile("games", ref); err != nil || size != 9 {
		t.Fatalf("evict = %d %v", size, err)
	}
	if _, err := c.EvictFile("games", ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("evict missing = %v", err)
	}
}

func TestSharedReservationsAndStagedAccounting(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, b := sharedFileStore(t, dir, 25), sharedFileStore(t, dir, 25)
	pa, err := a.Namespace("games", Quota{}).OpenPartial(ctx, "game")
	if err != nil {
		t.Fatal(err)
	}
	defer pa.Close()
	if err := pa.Reserve(ctx, 20); err != nil {
		t.Fatal(err)
	}
	if _, err := pa.Writer(ctx).Write([]byte("seven!!")); err != nil {
		t.Fatal(err)
	}
	pb, err := b.Namespace("other", Quota{}).OpenPartial(ctx, "another")
	if err != nil {
		t.Fatal(err)
	}
	defer pb.Close()
	if err := pb.Reserve(ctx, 6); !errors.Is(err, ErrQuotaFull) {
		t.Fatalf("oversubscription = %v", err)
	}
	// A waiting writer on node B must not hide node A's outstanding capacity.
	waitCtx, cancel := context.WithTimeout(ctx, time.Second)
	wait := make(chan error, 1)
	go func() {
		p, err := b.Namespace("games", Quota{}).OpenPartial(waitCtx, "game")
		if p != nil {
			p.Close()
		}
		wait <- err
	}()
	used, r, err := b.FileUsage()
	if err != nil || used != 7 || r != 13 {
		t.Fatalf("usage %d+%d %v", used, r, err)
	}
	cancel()
	if err := <-wait; !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected wait %v", err)
	}
	if err := pb.Reserve(ctx, 5); err != nil {
		t.Fatal(err)
	}
	pa.Close()
	used, r, err = b.FileUsage()
	if err != nil || used != 7 || r != 5 {
		t.Fatalf("released reservation %d+%d %v", used, r, err)
	}
	if _, ok := a.Namespace("games", Quota{}).LookupKey("game"); ok {
		t.Fatal("exposed incomplete transfer")
	}
	pb.Close()
	if freed, err := b.ClearFiles(); err != nil || freed != 7 {
		t.Fatalf("clear staged = %d %v", freed, err)
	}
}

func TestFilePoolQuotaInheritanceAndDigest(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := sharedFileStore(t, dir, 128<<30)
	ns := a.Namespace("games", Quota{})
	if ns.Quota().MaxBytes != 0 {
		t.Fatal("library should inherit media budget")
	}
	p, err := ns.OpenPartial(ctx, "large.iso")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Reserve(ctx, 32<<30); err != nil {
		t.Fatalf("large disc admission: %v", err)
	}
	p.Close()
	ns = a.Namespace("games", Quota{MaxBytes: 32})
	if err := ns.SetOwnerQuota(Quota{MaxBytes: 8}); err != nil {
		t.Fatal(err)
	}
	b := sharedFileStore(t, dir, 128<<30)
	ns = b.Namespace("games", Quota{MaxBytes: 64})
	if ns.Quota().MaxBytes != 8 {
		t.Fatal("owner quota lost after bind")
	}
	if _, err := ns.Put(ctx, "bad", bytes.NewReader(make([]byte, 9)), 9); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("limit ignored: %v", err)
	}
	if err := ns.SetOwnerQuota(Quota{}); err != nil || ns.Quota().MaxBytes != 64 {
		t.Fatalf("failed to restore manifest quota: %v", err)
	}
	if _, err := ns.PutWithExpectedSHA256(ctx, "bad", strings.NewReader("no"), 2, strings.Repeat("0", 64), ""); err == nil {
		t.Fatal("accepted bad checksum")
	}
	if u, r, err := a.FileUsage(); u != 0 || r != 0 || err != nil {
		t.Fatalf("failed upload left %d+%d: %v", u, r, err)
	}
}

func TestSharedIdleAdmissionUsesCompactCounter(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := sharedFileStore(t, dir, 1000)
	if _, err := a.Namespace("games", Quota{}).Put(ctx, "disc", strings.NewReader("abc"), 3); err != nil {
		t.Fatal(err)
	}
	b := sharedFileStore(t, dir, 1000)
	for i := 0; i < 2; i++ {
		u, r, e := b.FileUsage()
		if u != 3 || r != 0 || e != nil {
			t.Fatalf("usage = %d+%d %v", u, r, e)
		}
	}
	// A fresh namespace containing a deliberately unreadable index makes a
	// catalogue traversal observable. Idle segment puts need no such traversal.
	newDir := filepath.Join(dir, "sentinel")
	if err := os.Mkdir(newDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newDir, "index.json"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	// Read-only LookupKey and Quota checks must neither block on the pool
	// allocation lock nor invalidate the .idle-usage snapshot.
	lockFile, err := os.OpenFile(filepath.Join(dir, ".allocation.lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()
	if ok, err := tryFileLock(lockFile, true); err != nil || !ok {
		t.Fatalf("tryFileLock = (%v, %v)", ok, err)
	}
	nsB := b.Namespace("games", Quota{MaxBytes: 500})
	if q := nsB.Quota(); q.MaxBytes != 500 {
		t.Fatalf("Quota().MaxBytes = %d, want 500", q.MaxBytes)
	}
	if _, ok := nsB.LookupKey("disc"); !ok {
		t.Fatal("LookupKey missed published disc")
	}
	lockFile.Close()
	if _, err := os.Stat(filepath.Join(dir, ".idle-usage")); err != nil {
		t.Fatalf(".idle-usage removed by read-only LookupKey/Quota: %v", err)
	}
	if err := b.WithAllocation(ctx, func(a, r int64, _ segcache.FileCandidates) error {
		if a != 3 || r != 0 {
			t.Fatalf("counter = %d+%d", a, r)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestLeaseReleasedOnProcessExit(t *testing.T) {
	if dir := os.Getenv("ETHER_TEST_CRASH_CACHE"); dir != "" {
		ctx := context.Background()
		c := sharedFileStore(t, dir, 100)
		open, err := c.Namespace("games", Quota{}).OpenByKey("leased-disc")
		if err != nil {
			t.Fatal(err)
		}
		defer open.Close()
		p, err := c.Namespace("games", Quota{}).OpenPartial(ctx, "download")
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Reserve(ctx, 90); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Writer(ctx).Write([]byte("data")); err != nil {
			t.Fatal(err)
		}
		if err := p.Sync(); err != nil {
			t.Fatal(err)
		}
		fmt.Println("leased")
		bufio.NewReader(os.Stdin).ReadByte()
		os.Exit(0) // no Close; the OS releases the cross-node file lease
	}
	dir := t.TempDir()
	c := sharedFileStore(t, dir, 100)
	ref, err := c.Namespace("games", Quota{}).Put(context.Background(), "leased-disc", strings.NewReader("hello"), 5)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLeaseReleasedOnProcessExit$")
	cmd.Env = append(os.Environ(), "ETHER_TEST_CRASH_CACHE="+dir)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if cmd.ProcessState == nil {
			cmd.Wait()
		}
	})
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "leased" {
		t.Fatalf("child startup %q %v", line, err)
	}
	if u, r, e := c.FileUsage(); u != 9 || r != 86 || e != nil {
		t.Fatalf("other process %d+%d %v", u, r, e)
	}
	if n := c.ProtectedBytes(); n != 9 {
		t.Fatalf("protected %d", n)
	}
	if _, err := c.EvictFile("games", ref); !errors.Is(err, ErrFileInUse) {
		t.Fatalf("remote read could be evicted: %v", err)
	}
	in.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if u, r, e := c.FileUsage(); u != 9 || r != 0 || e != nil {
		t.Fatalf("after exit %d+%d %v", u, r, e)
	}
	if n, err := c.EvictFile("games", ref); err != nil || n != 5 {
		t.Fatalf("after process exit %d %v", n, err)
	}
	p, err := c.Namespace("games", Quota{}).OpenPartial(context.Background(), "download")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if p.Size() != 4 {
		t.Fatal("checkpoint lost")
	}
}

func BenchmarkSharedIdleAdmission(b *testing.B) {
	ctx := context.Background()
	c, err := Open(b.TempDir(), Options{Shared: true, SweepPeriod: -1})
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < 100; i++ {
		_, err = c.Namespace("games", Quota{}).Put(ctx, strconv.Itoa(i), strings.NewReader(strconv.Itoa(i)), -1)
		if err != nil {
			b.Fatal(err)
		}
	}
	c.FileUsage()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := c.WithAllocation(ctx, func(int64, int64, segcache.FileCandidates) error { return nil }); err != nil {
			b.Fatal(err)
		}
	}
}

func TestSharedPositionedTransferChargesHolesToDiskFloor(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, b := sharedFileStore(t, dir, 100), sharedFileStore(t, dir, 100)
	p, err := a.Namespace("games", Quota{}).OpenPartial(ctx, "disc")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Reset(PartialMeta{ContentLength: 100, RangeProgress: make([]int64, 2)}); err != nil {
		t.Fatal(err)
	}
	if err := p.Reserve(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := p.WriteRange(ctx, 1, []byte("end")); err != nil {
		t.Fatal(err)
	}
	if err := p.Sync(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*Cache{a, b} {
		u, r, e := c.FileUsage()
		if u != 3 || r != 97 || e != nil {
			t.Fatalf("positioned usage = %d+%d %v", u, r, e)
		}
		if got := c.ProtectedBytes(); got != 3 {
			t.Fatalf("protected %d", got)
		}
	}
}

func TestSharedVolumeGuardRejectsMissingMount(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	root := filepath.Join(dir, "nas", "plugin-media")
	gone := errors.New("volume disconnected")
	online := false
	opts := Options{Shared: true, SweepPeriod: -1, CheckVolume: func() error {
		if !online {
			return gone
		}
		return nil
	}}
	if _, err := Open(root, opts); !errors.Is(err, gone) {
		t.Fatalf("startup %v", err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("created a directory under missing mount")
	}
	online = true
	c, err := Open(root, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ns := c.Namespace("games", Quota{})
	p, err := ns.OpenPartial(ctx, "disc")
	if err != nil {
		t.Fatal(err)
	}
	online = false
	if err := p.Reserve(ctx, 20); !errors.Is(err, gone) {
		t.Fatalf("reserve %v", err)
	}
	if _, r, err := c.FileUsage(); !errors.Is(err, gone) || r != 0 {
		t.Fatalf("offline usage %d %v", r, err)
	}
	if err := p.Reset(PartialMeta{}); !errors.Is(err, gone) {
		t.Fatalf("reset %v", err)
	}
	p.Close()
}

func TestRecoverInterruptedFilePublication(t *testing.T) {
	dir := t.TempDir()
	c := sharedFileStore(t, dir, 100)
	ns := c.Namespace("games", Quota{})
	ref, err := ns.Put(context.Background(), "existing.iso", strings.NewReader("kept"), 4)
	if err != nil {
		t.Fatal(err)
	}
	h, _ := ref.Hash()
	// A crash after replacing the index must retain the file and its aliases.
	if err := os.WriteFile(filepath.Join(ns.dir, ".publishing"), []byte(ref), 0600); err != nil {
		t.Fatal(err)
	}
	c.Close()
	c = sharedFileStore(t, dir, 100)
	ns = c.Namespace("games", Quota{})
	if got, ok := ns.LookupKey("existing.iso"); !ok || got != ref {
		t.Fatal("lost published file")
	}
	// A crash before replacing the index leaves no readable file and no
	// permanent, unaccounted bytes.
	orphan := strings.Repeat("a", 64)
	if orphan == h {
		t.Fatal("unexpected test digest")
	}
	path := ns.blobPath(orphan)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("orphan"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ns.dir, ".publishing"), []byte("blob:"+orphan), 0600); err != nil {
		t.Fatal(err)
	}
	c.Close()
	c = sharedFileStore(t, dir, 100)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("orphan survived: %v", err)
	}
	if u, r, err := c.FileUsage(); u != 4 || r != 0 || err != nil {
		t.Fatalf("recovered usage %d+%d %v", u, r, err)
	}
}

// A lock-free LookupKey must not reload the index over a local mutation that
// has not been saved yet (a Put between updating memory and flushIndex).
func TestSharedLookupKeepsUnsavedLocalIndex(t *testing.T) {
	dir := t.TempDir()
	a, b := sharedFileStore(t, dir, 1<<30), sharedFileStore(t, dir, 1<<30)
	ctx := context.Background()
	nsA := a.Namespace("games", Quota{MaxBytes: 1 << 20})
	ref, err := nsA.Put(ctx, "one", strings.NewReader("first"), 5)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Namespace("games", Quota{MaxBytes: 1 << 20}).Put(ctx, "two", strings.NewReader("second"), 6); err != nil {
		t.Fatal(err)
	}
	nsA.mu.Lock()
	nsA.keys["pending"] = strings.TrimPrefix(string(ref), "blob:")
	nsA.dirty = true
	nsA.mu.Unlock()
	nsA.LookupKey("two")
	nsA.mu.Lock()
	_, kept := nsA.keys["pending"]
	dirty := nsA.dirty
	nsA.mu.Unlock()
	if !kept || !dirty {
		t.Fatalf("unsaved local index entry dropped (kept=%v dirty=%v)", kept, dirty)
	}
}

func TestSharedAllocationLockReopensAfterNilOrStaleFD(t *testing.T) {
	dir := t.TempDir()
	c := sharedFileStore(t, dir, 1<<20)
	ns := c.Namespace("games", Quota{})

	// Simulate an unlockFile failure having closed and cleared c.allocationFile.
	c.poolMu.Lock()
	if c.allocationFile == nil {
		c.poolMu.Unlock()
		t.Fatal("expected initial allocationFile")
	}
	_ = c.allocationFile.Close()
	c.allocationFile = nil
	c.poolMu.Unlock()

	if _, err := ns.Put(context.Background(), "disc", strings.NewReader("data"), 4); err != nil {
		t.Fatalf("Put after nil allocationFile: %v", err)
	}

	// Simulate a stale/broken fd after a shared mount reconnect without niling allocationFile.
	c.poolMu.Lock()
	if c.allocationFile == nil {
		c.poolMu.Unlock()
		t.Fatal("expected reopened allocationFile")
	}
	_ = c.allocationFile.Close()
	c.poolMu.Unlock()

	if u, r, err := c.FileUsage(); err != nil || u != 4 || r != 0 {
		t.Fatalf("FileUsage after stale allocationFile = (%d, %d, %v), want (4, 0, nil)", u, r, err)
	}

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := c.lockPool(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("lockPool after Close = %v, want ErrClosed", err)
	}
}

func TestOpenMapsPendingAndExclusiveEvictionLeaseToNotFound(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, b := sharedFileStore(t, dir, 1<<20), sharedFileStore(t, dir, 1<<20)
	a.BindPluginLibrary("plugin", "games")
	b.BindPluginLibrary("plugin", "games")
	_, openA, _ := a.HostBackends(nil)
	_, openB, _ := b.HostBackends(nil)

	nsA := a.Namespace("games", Quota{})
	nsB := b.Namespace("games", Quota{})
	ref, err := nsA.Put(ctx, "disc.iso", strings.NewReader("payload"), 7)
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := ref.Hash()

	// Local pending eviction must surface as a cache miss rather than ErrFileInUse.
	nsA.mu.Lock()
	if nsA.pendingBlobs == nil {
		nsA.pendingBlobs = make(map[string]bool)
	}
	nsA.pendingBlobs[hash] = true
	nsA.mu.Unlock()

	if _, ok := nsA.LookupKey("disc.iso"); ok {
		t.Fatal("LookupKey succeeded while blob was pending unlink")
	}
	if _, err := nsA.Open(ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open during pending unlink = %v, want ErrNotFound", err)
	}
	if _, err := openA(ctx, "plugin", string(ref)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cacheOpen during pending unlink = %v, want ErrNotFound", err)
	}
	if _, err := a.OpenPluginBlobForStat(ctx, "plugin", string(ref)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenPluginBlobForStat during pending unlink = %v, want ErrNotFound", err)
	}

	nsA.mu.Lock()
	delete(nsA.pendingBlobs, hash)
	nsA.mu.Unlock()

	// Remote exclusive eviction lease must surface as ErrNotFound before opening the body.
	evictLease, err := nsA.lease("read", hash, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nsB.Open(ref); !errors.Is(err, ErrNotFound) {
		evictLease.Close()
		t.Fatalf("Open against exclusive eviction lease = %v, want ErrNotFound", err)
	}
	if _, err := openB(ctx, "plugin", string(ref)); !errors.Is(err, ErrNotFound) {
		evictLease.Close()
		t.Fatalf("cacheOpen against exclusive eviction lease = %v, want ErrNotFound", err)
	}
	if _, err := b.OpenPluginBlobForStat(ctx, "plugin", string(ref)); !errors.Is(err, ErrNotFound) {
		evictLease.Close()
		t.Fatalf("OpenPluginBlobForStat against exclusive eviction lease = %v, want ErrNotFound", err)
	}
	evictLease.Close()
	_ = os.Remove(nsA.leasePath("read", hash))

	// A missing body on disk must release the tentative read lease before dropping the stale entry.
	if err := os.Remove(nsB.blobPath(hash)); err != nil {
		t.Fatal(err)
	}
	if _, err := nsB.Open(ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open missing file = %v, want ErrNotFound", err)
	}
	if u, _, err := b.FileUsage(); err != nil || u != 0 {
		t.Fatalf("FileUsage after healing missing file = (%d, %v), want (0, nil)", u, err)
	}
	if _, err := os.Stat(nsB.leasePath("read", hash)); !os.IsNotExist(err) {
		t.Fatalf("stale read lease survived failed Open: %v", err)
	}
}

func TestEvictionPassesStopOnZeroProgressAndHonorContext(t *testing.T) {
	ctx := context.Background()
	calls := 0
	var c *Cache
	var ns *Namespace
	var victimHash string

	c, err := Open(t.TempDir(), Options{
		Unified:      true,
		SweepPeriod:  -1,
		PoolCapacity: func() int64 { return 100 },
		MakeFileRoom: func(accounted, _, additional int64, candidates segcache.FileCandidates) error {
			if accounted+additional <= 100 {
				return nil
			}
			calls++
			list, err := candidates()
			if err != nil {
				return err
			}
			for _, cand := range list {
				if _, err := cand.Evict(); err != nil {
					return err
				}
			}
			if victimHash != "" {
				ns.mu.Lock()
				ns.dropEntryLocked(victimHash)
				ns.mu.Unlock()
			}
			return segcache.ErrFileUnlinkPending
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ns = c.Namespace("games", Quota{})
	ref, err := ns.Put(ctx, "victim", strings.NewReader("0123456789"), 10)
	if err != nil {
		t.Fatal(err)
	}
	victimHash, _ = ref.Hash()
	calls = 0

	if err := c.WithAllocation(ctx, func(accounted int64, unwritten int64, candidates segcache.FileCandidates) error {
		return c.options.MakeFileRoom(accounted, unwritten, 95, candidates)
	}); !errors.Is(err, segcache.ErrPoolFull) {
		t.Fatalf("WithAllocation zero-progress = %v, want ErrPoolFull", err)
	}
	if calls != 1 {
		t.Fatalf("WithAllocation MakeFileRoom calls = %d, want 1", calls)
	}

	ref2, err := ns.Put(ctx, "victim2", strings.NewReader("9876543210"), 10)
	if err != nil {
		t.Fatal(err)
	}
	victimHash, _ = ref2.Hash()
	calls = 0

	p, err := ns.OpenPartial(ctx, "next")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Reserve(ctx, 95); !errors.Is(err, ErrQuotaFull) {
		t.Fatalf("Reserve zero-progress = %v, want ErrQuotaFull", err)
	}
	if calls != 1 {
		t.Fatalf("Reserve MakeFileRoom calls = %d, want 1", calls)
	}

	// A sole selected partial whose os.Remove fails must be recorded in pass.skip
	// and skipped so the next eligible candidate is evicted instead of returning ErrQuotaFull.
	clock := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	seg, err := segcache.Open(t.TempDir(), 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer seg.Close()
	skipCache, err := Open(t.TempDir(), Options{
		Now:          func() time.Time { return clock },
		Unified:      true,
		SweepPeriod:  -1,
		PoolCapacity: seg.MediaFileCapacity,
		MakeFileRoom: seg.MakeFileRoom,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer skipCache.Close()
	skipNS := skipCache.Namespace("games", Quota{})

	stuck, err := skipNS.OpenPartial(ctx, "stuck")
	if err != nil {
		t.Fatal(err)
	}
	if err := stuck.Reset(PartialMeta{ETag: `"s1"`, ContentLength: 60}); err != nil {
		t.Fatal(err)
	}
	if _, err := stuck.Writer(ctx).Write(bytes.Repeat([]byte("s"), 40)); err != nil {
		t.Fatal(err)
	}
	stuckID := stuck.id
	if err := stuck.Close(); err != nil {
		t.Fatal(err)
	}

	clock = clock.Add(time.Minute)
	if _, err := skipNS.Put(ctx, "evictable", bytes.NewReader(bytes.Repeat([]byte("e"), 40)), 40); err != nil {
		t.Fatal(err)
	}

	stuckData := skipNS.partialDataPath(stuckID)
	if err := os.Remove(stuckData); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stuckData, "pin"), 0o755); err != nil {
		t.Fatal(err)
	}

	incoming, err := skipNS.OpenPartial(ctx, "incoming")
	if err != nil {
		t.Fatal(err)
	}
	defer incoming.Close()
	if err := incoming.Reserve(ctx, 50); err != nil {
		t.Fatalf("Reserve after skipping undeletable partial = %v, want nil", err)
	}
	if _, ok := skipNS.LookupKey("evictable"); ok {
		t.Fatal("next candidate was not evicted after skipping undeletable partial")
	}
	if err := incoming.Reserve(ctx, 70); !errors.Is(err, ErrQuotaFull) {
		t.Fatalf("Reserve with only undeletable partial remaining = %v, want ErrQuotaFull", err)
	}

	// Verify OpenPartial does not retain its caller context, while per-operation
	// contexts bound WithAllocation, Reserve, Writer, and WriteRange.
	sharedDir := t.TempDir()
	sc := sharedFileStore(t, sharedDir, 100)
	sns := sc.Namespace("games", Quota{})
	openCtx, cancelOpen := context.WithCancel(ctx)
	pSeq, err := sns.OpenPartial(openCtx, "stream-seq")
	if err != nil {
		t.Fatal(err)
	}
	defer pSeq.Close()
	pRange, err := sns.OpenPartial(openCtx, "stream-range")
	if err != nil {
		t.Fatal(err)
	}
	defer pRange.Close()
	if err := pRange.Reset(PartialMeta{ContentLength: 20, RangeProgress: make([]int64, 2)}); err != nil {
		t.Fatal(err)
	}
	cancelOpen()

	if _, err := pSeq.Writer(ctx).Write([]byte("ok")); err != nil {
		t.Fatalf("Writer after openCtx cancel = %v, want nil", err)
	}
	if _, err := pRange.WriteRange(ctx, 0, []byte("ok")); err != nil {
		t.Fatalf("WriteRange after openCtx cancel = %v, want nil", err)
	}

	lockFile, err := os.OpenFile(filepath.Join(sharedDir, ".allocation.lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()
	if ok, err := tryFileLock(lockFile, true); err != nil || !ok {
		t.Fatalf("tryFileLock = (%v, %v)", ok, err)
	}
	canceledCtx, cancelOp := context.WithCancel(ctx)
	cancelOp()

	if err := sc.WithAllocation(canceledCtx, func(int64, int64, segcache.FileCandidates) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("WithAllocation(canceled) = %v, want context.Canceled", err)
	}
	if err := pSeq.Reserve(canceledCtx, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("Reserve(canceled) = %v, want context.Canceled", err)
	}
	if _, err := pSeq.Writer(canceledCtx).Write([]byte("more")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Writer/ensureSpace(canceled) = %v, want context.Canceled", err)
	}
	if _, err := pRange.WriteRange(canceledCtx, 1, []byte("end")); !errors.Is(err, context.Canceled) {
		t.Fatalf("WriteRange/ensureSpace(canceled) = %v, want context.Canceled", err)
	}
	lockFile.Close()
}

func TestPrepareFileRoomRunsOutsidePoolLockAcrossEvictionPasses(t *testing.T) {
	ctx := context.Background()
	var c *Cache
	prepareCalls := 0
	admitCalls := 0
	chargedAdmits := 0

	var err error
	c, err = Open(t.TempDir(), Options{
		Unified:      true,
		SweepPeriod:  -1,
		PoolCapacity: func() int64 { return 100 },
		PrepareFileRoom: func(incoming int64) (segcache.PreparedFileRoom, error) {
			if !c.poolMu.TryLock() {
				t.Fatal("PrepareFileRoom ran while poolMu was held")
			}
			c.poolMu.Unlock()
			prepareCalls++
			sampleID := prepareCalls
			seenPasses := 0
			return func(staging bool, accounted, _, additional int64, candidates segcache.FileCandidates) error {
				admitCalls++
				seenPasses++
				if sampleID != prepareCalls {
					t.Fatalf("PreparedFileRoom sample replaced mid-admission: sample=%d current=%d", sampleID, prepareCalls)
				}
				// Match segcache.makeRoom: a staging admission is not charged
				// against the file cap (only the disk floor, unbounded here).
				// The cap is charged once, at commit, with staging=false.
				if staging {
					return nil
				}
				chargedAdmits++
				if accounted+additional <= 100 {
					return nil
				}
				list, err := candidates()
				if err != nil {
					return err
				}
				for _, cand := range list {
					if !cand.Deferred {
						t.Fatal("expected deferred candidate from eviction pass")
					}
					reclaimed, err := cand.Evict()
					if err != nil {
						return err
					}
					if reclaimed > 0 {
						return segcache.ErrFileUnlinkPending
					}
				}
				return segcache.ErrPoolFull
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ns := c.Namespace("games", Quota{})
	if _, err := ns.Put(ctx, "old", bytes.NewReader(bytes.Repeat([]byte("a"), 60)), 60); err != nil {
		t.Fatal(err)
	}
	prepareCalls, admitCalls, chargedAdmits = 0, 0, 0

	// Put(size=-1) reserves nothing up front, but its first Write reserves the
	// staged bytes (one staging prepare+admit, not charged against the cap).
	// Commit then takes one more room measurement outside poolMu and reuses
	// that single sample across both charged passes, around the deferred unlink.
	if _, err := ns.Put(ctx, "replacement", bytes.NewReader(bytes.Repeat([]byte("b"), 60)), -1); err != nil {
		t.Fatalf("Put replacement: %v", err)
	}
	if prepareCalls != 2 || admitCalls != 3 || chargedAdmits != 2 {
		t.Fatalf("Put passes = (%d prepare, %d admit, %d charged), want (2, 3, 2)", prepareCalls, admitCalls, chargedAdmits)
	}
	if _, ok := ns.LookupKey("old"); ok {
		t.Fatal("old file survived eviction")
	}

	prepareCalls, admitCalls, chargedAdmits = 0, 0, 0
	p, err := ns.OpenPartial(ctx, "partial")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Reserve(ctx, 60); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if prepareCalls != 1 || admitCalls != 2 || chargedAdmits != 2 {
		t.Fatalf("Reserve passes = (%d prepare, %d admit, %d charged), want (1, 2, 2)", prepareCalls, admitCalls, chargedAdmits)
	}
}

// The segment cache's admissible room counts whole files and a growing
// partial's reservation as soon as they are admitted.
func TestMediaCacheRoomCountsFileReservations(t *testing.T) {
	ctx := context.Background()
	seg, err := segcache.Open(t.TempDir(), 1000, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer seg.Close()
	if err := seg.Account(ctx); err != nil {
		t.Fatal(err)
	}
	files, err := Open(t.TempDir(), Options{
		Unified:         true,
		SweepPeriod:     -1,
		PoolCapacity:    seg.MediaFileCapacity,
		PrepareFileRoom: seg.PrepareFileRoom,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	seg.SetFilePool(files)
	ns := files.Namespace("games", Quota{})
	if _, err := ns.Put(ctx, "whole", bytes.NewReader(bytes.Repeat([]byte("w"), 200)), 200); err != nil {
		t.Fatal(err)
	}
	if got := seg.AdmissibleRoom(); got != 749 {
		t.Fatalf("room with a 200-byte file: %d, want 749", got)
	}
	p, err := ns.OpenPartial(ctx, "growing")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Reserve(ctx, 400); err != nil {
		t.Fatal(err)
	}
	if got := seg.AdmissibleRoom(); got != 349 {
		t.Fatalf("room with 400 bytes reserved: %d, want 349", got)
	}
	if err := p.Reserve(ctx, 500); err != nil {
		t.Fatal(err)
	}
	if got := seg.AdmissibleRoom(); got != 249 {
		t.Fatalf("room after the reservation grew to 500: %d, want 249", got)
	}
}
