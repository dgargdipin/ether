package markers

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

const markerCacheBackfill = "markers_cache_invalidation"
const markerCacheResetTable = `CREATE TABLE IF NOT EXISTS markers_cache_reset(id INTEGER PRIMARY KEY CHECK(id=1));`
const currentMarkerCache = `(cache_format=1 OR NOT EXISTS(SELECT 1 FROM markers_cache_reset WHERE id=1))`

func init() {
	// Old ranges cannot distinguish an explicit whole-title range from
	// empty endpoints. Hide them immediately and reclaim them after listen.
	store.Register("markers", 5, markerCacheResetTable+
		`INSERT INTO markers_cache_reset(id) VALUES(1);`+store.BackfillPending(markerCacheBackfill))
	// Databases that already ran the old DELETE have no reset row, so
	// their valid cached ranges are still usable.
	store.Register("markers", 6, markerCacheResetTable+
		`ALTER TABLE markers_cache ADD COLUMN cache_format INTEGER NOT NULL DEFAULT 0;`)
	store.RegisterBackfill(markerCacheBackfill, "markers", 6, invalidateMarkerCache, invalidateMarkerCache)
	// Include the reset row in logical snapshots taken during the backfill.
	store.RegisterRestore(markerCacheBackfill, func(_ context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if !store.RestoreImportedTable(ctx, "markers_cache") {
				return nil
			}
			reset := store.RestoreSourceVersion(ctx, "markers") < 5
			if !reset {
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM markers_cache_reset WHERE id=1)`).Scan(&reset); err != nil {
					return err
				}
			}
			if !reset {
				return nil
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM markers_cache WHERE cache_format=0`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM markers_cache_reset WHERE id=1`)
			return err
		}, nil
	})
}

func invalidateMarkerCache(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	r, err := store.NextKeyRange(ctx, tx, "markers_cache", "", "rating_key,runtime_ms", cursor, 256)
	if err != nil {
		return "", false, err
	}
	// A lookup that refreshed the same key while this upgrade ran survives.
	if _, err := tx.ExecContext(ctx, `DELETE FROM markers_cache WHERE cache_format=0 AND `+r.Where, r.Args...); err != nil {
		return "", false, err
	}
	if r.Last {
		_, err = tx.ExecContext(ctx, `DELETE FROM markers_cache_reset WHERE id=1`)
	}
	return r.Next, r.Last, err
}
