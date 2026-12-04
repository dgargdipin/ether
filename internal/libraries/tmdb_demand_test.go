package libraries

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func demand(t *testing.T, s *Service) (movies, shows bool) {
	t.Helper()
	return s.TMDBDemand(context.Background())
}

// Background TMDB work follows the libraries that exist: the built-in ones
// and any catalogue library with the TMDB source count; collections do not.
func TestTMDBDemandFollowsLibraries(t *testing.T) {
	s, _ := openService(t)
	ctx := context.Background()
	if m, sh := demand(t, s); !m || !sh {
		t.Fatalf("seeded libraries: movies=%t shows=%t", m, sh)
	}

	if err := s.Delete(ctx, core.LibraryMovies); err != nil {
		t.Fatal(err)
	}
	if m, sh := demand(t, s); m || !sh {
		t.Fatalf("after deleting Movies: movies=%t shows=%t", m, sh)
	}

	// A custom catalogue library on the TMDB movie source brings movies back.
	custom, err := s.Create(ctx, "Curated", core.TypeMovie, nil, "show", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := demand(t, s); !m {
		t.Fatal("a catalogue library with TMDB rules did not count")
	}
	if err := s.Delete(ctx, custom.ID); err != nil {
		t.Fatal(err)
	}
	if m, _ := demand(t, s); m {
		t.Fatal("a deleted catalogue library still counted")
	}

	// A catalogue library on another source does not draw on TMDB.
	other, err := s.Create(ctx, "Elsewhere", core.TypeMovie, nil, "show", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetSources(ctx, other.ID, []string{"manual"}); err != nil {
		t.Fatal(err)
	}
	if m, _ := demand(t, s); m {
		t.Fatal("a library on the manual source counted as TMDB")
	}

	for _, id := range []core.LibraryID{core.LibraryShows} {
		if err := s.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if m, sh := demand(t, s); m || sh {
		t.Fatalf("no TMDB library left: movies=%t shows=%t", m, sh)
	}
}

// A collection library draws on titles it picked, not on the catalogue.
func TestTMDBDemandIgnoresCollectionLibraries(t *testing.T) {
	s, _ := openService(t)
	ctx := context.Background()
	for _, id := range []core.LibraryID{core.LibraryMovies, core.LibraryShows} {
		if err := s.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CreateCollection(ctx, "Picks", 7, core.TypeMovie, core.Presentations{}); err != nil {
		t.Fatal(err)
	}
	if m, sh := demand(t, s); m || sh {
		t.Fatalf("collection library counted: movies=%t shows=%t", m, sh)
	}
}

func TestRestoreBuiltinClearsTheTombstone(t *testing.T) {
	s, _ := openService(t)
	ctx := context.Background()
	if _, err := s.RestoreBuiltin(ctx, core.TypeMovie); err != core.ErrNotFound {
		t.Fatalf("restoring a live library: %v", err)
	}
	if err := s.Delete(ctx, core.LibraryMovies); err != nil {
		t.Fatal(err)
	}
	if id, deleted, err := s.DeletedBuiltin(ctx, core.TypeMovie); err != nil || !deleted || id != core.LibraryMovies {
		t.Fatalf("DeletedBuiltin = %v %t %v", id, deleted, err)
	}
	lib, err := s.RestoreBuiltin(ctx, core.TypeMovie)
	if err != nil || lib.ID != core.LibraryMovies || lib.Name != "Movies" {
		t.Fatalf("restore: %+v %v", lib, err)
	}
	if m, _ := demand(t, s); !m {
		t.Fatal("restoring Movies did not bring movie demand back")
	}
	if _, deleted, _ := s.DeletedBuiltin(ctx, core.TypeMovie); deleted {
		t.Fatal("tombstone kept")
	}
	// A restart does not recreate or lose it.
	libs, err := s.List(ctx)
	if err != nil || len(libs) != 2 {
		t.Fatalf("libraries after restore: %d %v", len(libs), err)
	}
	if _, err := s.RestoreBuiltin(ctx, core.MediaType("book")); err != ErrInvalid {
		t.Fatalf("restoring a non-builtin type: %v", err)
	}
}
