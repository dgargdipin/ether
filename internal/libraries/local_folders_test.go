package libraries_test

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestCreateLocalFoldersLibrary(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	svc, err := libraries.New(ctx, db, libraries.Options{})
	if err != nil {
		t.Fatal(err)
	}
	lib, err := svc.CreateLocalFolders(ctx, "Home Videos and Rips", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	if lib.Source != core.LibraryLocalFolders || lib.MediaType != "" {
		t.Fatalf("lib = %+v", lib)
	}
	want := core.LocalCatalogueSource(lib.ID)
	if len(lib.Sources) != 1 || lib.Sources[0] != want {
		t.Fatalf("sources = %v, want [%s]", lib.Sources, want)
	}
	if lib.Present.Vela == nil || lib.Present.Vela.Type != "mixed" {
		t.Fatalf("Present.Vela = %+v, want mixed", lib.Present.Vela)
	}
	if lib.Present.MediaBrowser == nil || lib.Present.MediaBrowser.CollectionType != "mixed" {
		t.Fatalf("Present.MediaBrowser = %+v, want mixed", lib.Present.MediaBrowser)
	}
	if lib.Present.Plex == nil || lib.Present.Plex.Base != "movie" {
		t.Fatalf("Present.Plex = %+v, want movie", lib.Present.Plex)
	}
	tabs := core.DefaultLocalFoldersTabs()
	savedTabs, err := svc.SetTabs(ctx, lib.ID, tabs, nil)
	if err != nil {
		t.Fatalf("SetTabs(DefaultLocalFoldersTabs): %v", err)
	}
	hasFoldersTab := slices.ContainsFunc(savedTabs, func(tab core.LibraryTab) bool {
		return tab.Key == "folders" && tab.Level == "folder" && tab.Layout == core.TabLayoutGrid
	})
	if !hasFoldersTab {
		t.Fatalf("savedTabs missing folders tab: %+v", savedTabs)
	}
	got, err := svc.Get(ctx, lib.ID)
	if err != nil || got.Source != core.LibraryLocalFolders || len(got.Tabs) != len(tabs) {
		t.Fatalf("reload = %+v, %v", got, err)
	}
	resolved := libraries.ResolveLocalFoldersPresentations(got.Present, got.PresentOverrides)
	if resolved.Effective.Vela == nil || resolved.Effective.Vela.Type != "mixed" {
		t.Fatalf("resolved.Effective.Vela = %+v", resolved.Effective.Vela)
	}
	if resolved.Effective.MediaBrowser == nil || resolved.Effective.MediaBrowser.CollectionType != "mixed" {
		t.Fatalf("resolved.Effective.MediaBrowser = %+v", resolved.Effective.MediaBrowser)
	}
	if resolved.Effective.Plex == nil || resolved.Effective.Plex.Base != "movie" {
		t.Fatalf("resolved.Effective.Plex = %+v", resolved.Effective.Plex)
	}
}
