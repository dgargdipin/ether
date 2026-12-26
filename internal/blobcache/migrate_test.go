package blobcache

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestImportLegacyVerifiesBeforeRemovingAndPreservesAlias(t *testing.T) {
	ctx := context.Background()
	oldDir := t.TempDir()
	old, err := Open(oldDir, Options{SweepPeriod: -1})
	if err != nil {
		t.Fatal(err)
	}
	lib := old.Namespace("games", Quota{})
	ref, err := lib.Put(ctx, "game.iso", strings.NewReader("disc"), 4)
	if err != nil {
		t.Fatal(err)
	}
	other, err := lib.Put(ctx, "other.iso", strings.NewReader("bad!"), 4)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	h, _ := other.Hash()
	bad := filepath.Join(oldDir, "games", h[:2], h)
	if err := os.WriteFile(bad, []byte("oops"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	open := func() *Cache {
		c, e := Open(dir, Options{SweepPeriod: -1, Unified: true})
		if e != nil {
			t.Fatal(e)
		}
		return c
	}
	dst := open()
	if e := dst.ImportLegacy(ctx, oldDir); e == nil {
		t.Fatal("corrupt source accepted")
	}
	if _, e := os.Stat(bad); e != nil {
		t.Fatal("lost corrupt source", e)
	}
	good, _ := ref.Hash()
	if _, e := os.Stat(filepath.Join(oldDir, "games", good[:2], good)); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("verified source still present", e)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	dst = open()
	defer dst.Close()
	ns := dst.Namespace("games", Quota{})
	if r, ok := ns.LookupKey("game.iso"); !ok || r != ref {
		t.Fatalf("lost alias %v %v", r, ok)
	}
	r, e := ns.Open(ref)
	if e != nil {
		t.Fatal(e)
	}
	content, e := io.ReadAll(r)
	r.Close()
	if e != nil || string(content) != "disc" || r.Name() != "game.iso" {
		t.Fatalf("offline read: %s, %s, %v", content, r.Name(), e)
	}
	if err := os.WriteFile(bad, []byte("bad!"), 0600); err != nil {
		t.Fatal(err)
	}
	if e := dst.ImportLegacy(ctx, oldDir); e != nil {
		t.Fatal(e)
	}
	if e := dst.ImportLegacy(ctx, oldDir); e != nil {
		t.Fatal("repeat", e)
	}
}

func TestMergeAliasesReplacesEvictingConflict(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, b := sharedFileStore(t, dir, 1<<20), sharedFileStore(t, dir, 1<<20)
	nsA := a.Namespace("games", Quota{})
	nsB := b.Namespace("games", Quota{})

	oldRef, err := nsA.Put(ctx, "slot", strings.NewReader("old-body"), 8)
	if err != nil {
		t.Fatal(err)
	}
	newRef, err := nsB.Put(ctx, "fresh", strings.NewReader("new-body"), 8)
	if err != nil {
		t.Fatal(err)
	}
	oldHash, _ := oldRef.Hash()
	newHash, _ := newRef.Hash()

	// Remote eviction holding an exclusive read lease on the conflicting target
	// must allow AddAliases to replace the alias without opening the target.
	evictLease, err := nsA.lease("read", oldHash, true)
	if err != nil {
		t.Fatal(err)
	}
	defer evictLease.Close()

	if err := nsB.AddAliases(newRef, []string{"slot"}); err != nil {
		t.Fatalf("AddAliases during remote eviction: %v", err)
	}
	if got, ok := nsB.LookupKey("slot"); !ok || got != newRef {
		t.Fatalf("LookupKey(slot) = (%s, %v), want %s", got, ok, newRef)
	}

	// Local pending eviction on the conflicting target must likewise allow replacement.
	thirdRef, err := nsB.Put(ctx, "third", strings.NewReader("third-body"), 10)
	if err != nil {
		t.Fatal(err)
	}
	nsB.mu.Lock()
	if nsB.pendingBlobs == nil {
		nsB.pendingBlobs = make(map[string]bool)
	}
	nsB.pendingBlobs[newHash] = true
	nsB.mu.Unlock()
	defer func() {
		nsB.mu.Lock()
		delete(nsB.pendingBlobs, newHash)
		nsB.mu.Unlock()
	}()

	if err := nsB.AddAliases(thirdRef, []string{"slot"}); err != nil {
		t.Fatalf("AddAliases during local pending eviction: %v", err)
	}
	if got, ok := nsB.LookupKey("slot"); !ok || got != thirdRef {
		t.Fatalf("LookupKey(slot) = (%s, %v), want %s", got, ok, thirdRef)
	}
}
