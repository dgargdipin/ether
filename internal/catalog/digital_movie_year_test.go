package catalog

import (
	"bytes"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDigitalMovieYearMigrationRepairsStoredYears(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	cinema := time.Date(2025, 9, 5, 0, 0, 0, 0, time.UTC)
	digital := time.Date(2020, 7, 3, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		id   int64
		kind int
	}{
		{556574, 4},
		{556575, 5},
	} {
		key := core.MovieKey(tc.id)
		title := core.Title{Key: key, IDs: core.IDs{TMDB: tc.id}, Type: core.TypeMovie, Title: "Film", Year: 2025, Released: cinema, PrimaryReleased: cinema, YearSource: yearSourcePrimary}
		if err := c.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
		if _, err := c.db.ExecContext(ctx, "INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES (?,'US',?,?)", key, tc.kind, digital.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.db.ExecContext(ctx, digitalMovieYearMigration(store.DialectOf(c.db))); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]int{556574: 2020, 556575: 2025} {
		title, err := c.StoredTitle(ctx, core.MovieKey(id))
		if err != nil {
			t.Fatal(err)
		}
		if title.Year != want || !title.Released.Equal(cinema) {
			t.Errorf("movie %d: year %d, date %s", id, title.Year, title.Released)
		}
	}
}

func TestLogicalRestoreRepairsPre88MovieYear(t *testing.T) {
	ctx := t.Context()
	source := newChunkTestCatalog(t)
	cinema := time.Date(2025, 9, 5, 0, 0, 0, 0, time.UTC)
	digital := time.Date(2020, 7, 3, 0, 0, 0, 0, time.UTC)
	key := core.MovieKey(556574)
	title := core.Title{Key: key, IDs: core.IDs{TMDB: 556574}, Type: core.TypeMovie, Title: "Film", Year: 2025, Released: cinema, PrimaryReleased: cinema, YearSource: yearSourcePrimary}
	if err := source.UpsertDetailedTitle(ctx, title); err != nil {
		t.Fatal(err)
	}
	if _, err := source.db.ExecContext(ctx, "INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES (?,'US',4,?)", key, digital.Unix()); err != nil {
		t.Fatal(err)
	}
	// Migration 88 only changes data. Export the same schema with its
	// pre-88 migration history and the year the older server would store.
	if _, err := source.db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE component='catalog' AND version>=88"); err != nil {
		t.Fatal(err)
	}
	var dump bytes.Buffer
	if err := store.ExportLogical(ctx, source.db, &dump); err != nil {
		t.Fatal(err)
	}
	target := newChunkTestCatalog(t)
	if err := store.ImportLogical(store.WithBackupRestore(ctx), target.db, &dump); err != nil {
		t.Fatal(err)
	}
	got, err := target.StoredTitle(ctx, key)
	if err != nil || got.Year != 2020 || !got.Released.Equal(cinema) {
		t.Fatalf("restored title = %+v, %v", got, err)
	}
}
