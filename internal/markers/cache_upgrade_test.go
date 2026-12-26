package markers

import (
	"bytes"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestMarkerCacheInvalidationDuringUpgrade(t *testing.T) {
	ctx := t.Context()
	old := store.WithMigrationCeiling(ctx, map[string]int{"markers": 4, markerCacheBackfill: 0})
	var db *sql.DB
	var err error
	if url := os.Getenv(store.TestPostgresEnv); url != "" {
		db, err = store.OpenTestPostgres(old, url)
	} else {
		db, err = store.Open(old, t.TempDir())
	}
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const duration = time.Minute
	key, stale := core.EpisodeKey(42, 1, 1), core.EpisodeKey(42, 1, 2)
	for _, k := range []core.RatingKey{key, stale} {
		if _, err := db.ExecContext(ctx, `INSERT INTO markers_cache(rating_key,runtime_ms,ranges,expires_at) VALUES(?,?,'[]',?)`,
			int64(k), duration.Milliseconds(), now.Add(time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Migrate(store.WithMigrationCeiling(ctx, map[string]int{markerCacheBackfill: 0}), db); err != nil {
		t.Fatal(err)
	}
	service := func(db *sql.DB) *Service {
		s := New(Options{DB: db, Enabled: true, Now: func() time.Time { return now }})
		t.Cleanup(s.Close)
		return s
	}
	s := service(db)
	page := s.WithCachedMarkerPage(ctx, []core.RatingKey{key})
	if _, ok, err := s.cached(page, key, duration); err != nil || ok {
		t.Fatalf("legacy cache page lookup hit = %v, %v", ok, err)
	}
	if _, ok, err := s.cached(ctx, key, duration); err != nil || ok {
		t.Fatalf("legacy cache lookup hit = %v, %v", ok, err)
	}
	var physical int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM markers_cache`).Scan(&physical); err != nil || physical != 2 {
		t.Fatalf("before backfill: %d physical rows, %v", physical, err)
	}
	if err := s.Put(ctx, key, duration, []Marker{{Type: "intro", StartMS: 1000, EndMS: 2000}}); err != nil {
		t.Fatal(err)
	}
	check := func(db *sql.DB, s *Service, wantPhysical int) {
		t.Helper()
		coverage, err := s.Coverage(ctx, 42)
		if err != nil || coverage.CachedEpisodes != 1 || coverage.IntroEpisodes != 1 {
			t.Fatalf("coverage = %+v, %v", coverage, err)
		}
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM markers_cache`).Scan(&physical); err != nil || physical != wantPhysical {
			t.Fatalf("physical rows = %d, %v; want %d", physical, err, wantPhysical)
		}
	}
	check(db, s, 2)
	var dump bytes.Buffer
	if err := store.ExportLogical(ctx, db, &dump); err != nil {
		t.Fatal(err)
	}
	restored := store.OpenTest(t)
	if err := store.ImportLogical(ctx, restored, &dump); err != nil {
		t.Fatal(err)
	}
	check(restored, service(restored), 1)
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	check(db, s, 1)
}
