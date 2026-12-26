package pluginitems

import (
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestCatalogueRevisionStaysWithCommittedRowsDuringWrite(t *testing.T) {
	// No wall-clock budget: opening and migrating a fresh file database
	// takes as long as the machine needs. A real hang still ends at the
	// go test -timeout, with every goroutine's stack.
	ctx := t.Context()
	db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "paging.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := New(ctx, db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	reader, err := New(ctx, db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	const libraryID = 83
	const pluginID = "test.catalogue-revision"
	decl := sampleBookDecl()
	if _, err := s.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertItems(ctx, pluginID, decl.Key, []core.KindItem{
		{ID: "series", Level: "series", Title: "Series"},
		{ID: "a", ParentID: "series", Level: "book", Title: "Alpha"},
		{ID: "b", ParentID: "series", Level: "book", Title: "Beta"},
	}); err != nil {
		t.Fatal(err)
	}
	before, ok := reader.CommittedCatalogueRevision(ctx)
	if !ok {
		t.Fatal("initial revision unavailable")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE plugin_items SET sort_title = ? WHERE library_id = ? AND external_id = ?", "aardvark", libraryID, "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.bumpKindSyncStateTx(ctx, tx, pluginID, decl.Key, libraryID, s.now().Unix(), false); err != nil {
		t.Fatal(err)
	}
	readFirst := func(want string) {
		t.Helper()
		page, err := reader.Browse(ctx, BrowseQuery{LibraryID: libraryID, Level: "book", NoTotal: true, Limit: 1})
		if err != nil || len(page.Items) != 1 || page.Items[0].ID != want {
			t.Fatalf("first item = %v, err = %v, want %q", browseSkipIDs(page.Items), err, want)
		}
	}
	readFirst("a")
	if during, ok := reader.CommittedCatalogueRevision(ctx); !ok || during != before {
		t.Fatalf("overlapping reader saw revision %d (available %t), want committed revision %d", during, ok, before)
	}
	if err := s.commitCatalogueWrite(ctx, tx); err != nil {
		t.Fatal(err)
	}
	readFirst("b")
	if after, ok := reader.CommittedCatalogueRevision(ctx); !ok || after == before {
		t.Fatalf("committed reader saw revision %d (available %t), want a revision different from %d", after, ok, before)
	}
}
