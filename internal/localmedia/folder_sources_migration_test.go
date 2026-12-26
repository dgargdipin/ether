package localmedia_test

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestFolderSourcesMigration(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	libs, err := libraries.New(ctx, db, libraries.Options{})
	if err != nil {
		t.Fatal(err)
	}
	lib, err := libs.CreateLocalFolders(ctx, "Home Media", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	local, err := localmedia.New(db, localmedia.Options{})
	if err != nil {
		t.Fatal(err)
	}
	first, err := local.CreateRoot(ctx, lib.ID, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	second, err := local.CreateRoot(ctx, lib.ID, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	add(t, local, first.ID, "Holiday.mkv", 51)
	file := onlyFile(t, local, first.ID, "")
	if err := local.ResolveNeedsLook(ctx, file.ID, localmedia.ManualMatch{Kind: "personal"}); err != nil {
		t.Fatal(err)
	}

	if _, err := db.ExecContext(ctx, "UPDATE libraries SET source=?, sources=?, hidden=1 WHERE id=?", "local-folders", `["`+core.LocalCatalogueSource(lib.ID)+`"]`, lib.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE component='localmedia' AND version=26"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "DROP INDEX local_needs_look_by_root"); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}

	libs.Touch()
	got, err := libs.Get(ctx, lib.ID)
	want := []string{core.FolderSource(first.ID), core.FolderSource(second.ID)}
	if err != nil || got.Source != core.LibraryCatalog || !got.Hidden || got.Name != lib.Name || !slices.Equal(got.Sources, want) {
		t.Fatalf("migrated library: %+v (%v), want sources %v", got, err, want)
	}
	personal, err := local.ListPersonal(ctx, lib.ID, 10, 0)
	if err != nil || len(personal) != 1 || personal[0].FileID != file.ID {
		t.Fatalf("personal file after migration: %+v (%v), want file %d", personal, err, file.ID)
	}
}
