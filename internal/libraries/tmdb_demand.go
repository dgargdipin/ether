package libraries

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// Built-in TMDB catalogue source ids, one per media type.
const (
	TMDBMoviesSource = "tmdb-movies"
	TMDBShowsSource  = "tmdb-tv"
)

// drawsOnTMDB reports which types a library draws titles from the TMDB
// catalogue for. A built-in Movies or TV Shows library does, and so does a
// catalogue library with the TMDB source (rules narrow what it shows, not
// where titles come from). A collection or plugin library brings its own
// titles and does not.
func drawsOnTMDB(lib core.Library) (movies, shows bool) {
	if lib.Source != core.LibraryBuiltin && lib.Source != core.LibraryCatalog {
		return false, false
	}
	return slices.Contains(lib.Sources, TMDBMoviesSource), slices.Contains(lib.Sources, TMDBShowsSource)
}

// IsGeneratedCatalogue reports whether a seeded library still includes its
// full TMDB catalogue. Owner-created libraries have their own IDs, even when
// they draw on the same source.
func IsGeneratedCatalogue(lib core.Library) bool {
	movies, shows := drawsOnTMDB(lib)
	return lib.ID == core.LibraryMovies && movies || lib.ID == core.LibraryShows && shows
}

// TMDBDemand reports whether any live (not deleted) library draws on the
// TMDB catalogue for movies and for shows. Background TMDB work follows it:
// with no library for a type, that type is not indexed. A read error reports
// both, so a database fault never stops indexing.
func (s *Service) TMDBDemand(ctx context.Context) (movies, shows bool) {
	snap, err := s.loadSnapshot(ctx)
	if err != nil {
		return true, true
	}
	return snap.tmdbMovies, snap.tmdbShows
}

// DeletedBuiltin is the id of a deleted built-in Movies or TV Shows library
// for a media type, when the owner has removed it.
func (s *Service) DeletedBuiltin(ctx context.Context, mt core.MediaType) (core.LibraryID, bool, error) {
	id, ok := builtinID(mt)
	if !ok {
		return 0, false, nil
	}
	var deleted int
	if err := s.db.QueryRowContext(ctx, `SELECT deleted FROM libraries WHERE id=?`, int64(id)).Scan(&deleted); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, err
	}
	return id, deleted != 0, nil
}

// RestoreBuiltin brings back a deleted built-in Movies or TV Shows library,
// clearing its tombstone. The original row returns with its name, rules,
// presentation and item references intact.
func (s *Service) RestoreBuiltin(ctx context.Context, mt core.MediaType) (core.Library, error) {
	id, ok := builtinID(mt)
	if !ok {
		return core.Library{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return core.Library{}, err
	}
	defer tx.Rollback()
	lib, err := s.scanLibrary(tx.QueryRowContext(ctx, `UPDATE libraries SET deleted=0, updated_at=? WHERE id=? AND deleted=1 RETURNING `+libraryCols,
		s.now().Unix(), int64(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return core.Library{}, core.ErrNotFound
	}
	if err != nil {
		return core.Library{}, err
	}
	if err := tx.Commit(); err != nil {
		return core.Library{}, err
	}
	s.changed()
	return lib, nil
}

func builtinID(mt core.MediaType) (core.LibraryID, bool) {
	switch mt {
	case core.TypeMovie:
		return core.LibraryMovies, true
	case core.TypeShow:
		return core.LibraryShows, true
	}
	return 0, false
}
