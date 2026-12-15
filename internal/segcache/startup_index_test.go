package segcache

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"
)

func TestWriterDoesNotWaitForSlowIndex(t *testing.T) {
	c := openT(t, t.TempDir(), 1000)
	c.indexMu.Lock()
	defer c.indexMu.Unlock()
	if err := c.MakeFileRoom(0, 0, 100, nil); err != nil {
		t.Fatal(err)
	}
}

func TestPutProceedsWithStartupIndexHeld(t *testing.T) {
	c := openT(t, t.TempDir(), 1000)
	c.SetFilePool(&startupFilePool{})
	c.indexMu.Lock()
	defer c.indexMu.Unlock()

	for _, id := range []string{"first", "second"} {
		if err := c.Put(id, 0, make([]byte, 400)); err != nil {
			t.Fatal(err)
		}
		if !c.Has(id, 0) {
			t.Fatalf("missing segment for %s", id)
		}
	}
	if c.indexed.Load() {
		t.Fatal("startup index unexpectedly finished")
	}
}

func TestStartupAccountingReconcilesBudget(t *testing.T) {
	dir := t.TempDir()
	old := openT(t, dir, 0)
	mustPut(t, old, "pinned", 0, make([]byte, 600))
	mustPut(t, old, "idle", 0, make([]byte, 200))
	older := time.Unix(1, 0)
	if err := os.Chtimes(segPath(old, "idle", 0), older, older); err != nil {
		t.Fatal(err)
	}
	if err := old.Pin("pinned", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	c := openT(t, dir, 1000)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := &startupFilePool{}
	c.SetFilePool(pool)
	if err := c.Put("new", 0, make([]byte, 300)); err != nil {
		t.Fatal(err)
	}
	pool.mu.Lock()
	pool.afterAllocation = cancel // Stop RunAccounting after the first trim.
	pool.mu.Unlock()
	c.RunAccounting(ctx)
	if !c.indexed.Load() {
		t.Fatal("startup indexing did not complete")
	}
	if used, _ := c.Usage(); used != 900 || c.Has("idle", 0) || !c.Has("pinned", 0) || !c.Has("new", 0) {
		t.Fatalf("startup should evict only the idle segment, leaving 900 bytes, got %d", used)
	}
	if err := c.MakeFileRoom(0, 0, 500, nil); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("admission against reconciled pinned bytes returned %v", err)
	}
}

type startupFilePool struct {
	mu              sync.Mutex
	afterAllocation func()
}

func (p *startupFilePool) WithAllocation(fn func(int64, int64, FileCandidates) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	err := fn(0, 0, nil)
	if p.afterAllocation != nil {
		p.afterAllocation()
	}
	return err
}

func (*startupFilePool) FileUsage() (int64, int64, error) { return 0, 0, nil }
