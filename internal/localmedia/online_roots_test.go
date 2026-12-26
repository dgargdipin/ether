package localmedia

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// A folder is added inside its caller's transaction. An answer read before the
// commit, while the transaction is open, must not be remembered past it.
func TestFolderAddedInOpenTransactionIsSeenAfterCommit(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := New(db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	expect := func(when string, want bool) {
		t.Helper()
		if got, err := s.hasOnlineReleaseRoots(ctx); err != nil || got != want {
			t.Fatalf("%s: online folder %v, %v; want %v", when, got, err, want)
		}
	}
	expect("no folder", false)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ids, _, err := s.AddFolderSources(ctx, tx, 1, []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	expect("before the commit", false)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	expect("after the commit", true)
	if err := s.RemoveRoot(ctx, ids[0], true); err != nil {
		t.Fatal(err)
	}
	expect("folder removed", false)
	if _, err := s.CreateRoot(ctx, 1, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	expect("another folder", true)
}
