package catalog

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/schedule"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// Earlier upgrades sampled new indexes with analysis_limit=1000. For
	// low-cardinality prefixes such as type, that can underestimate a range
	// by two orders of magnitude and displace the selective per-show index.
	// Repair existing catalogues once; future index migrations use full stats.
	store.Register("catalog", 43, `PRAGMA analysis_limit=0; ANALYZE catalog_titles;`)
	store.RegisterDialect("catalog", 43, store.Postgres, `SELECT 1;`)
}

// RunPlannerStats repairs old estimates after large imports or on a timer.
// New TV rows can need usable estimates before the next maintenance window.
func (c *Catalog) RunPlannerStats(ctx context.Context) {
	if store.DialectOf(c.db) != store.SQLite || c.plannerStatsWake == nil {
		return
	}
	for ctx.Err() == nil {
		timer := time.NewTimer(13 * time.Minute)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-c.plannerStatsWake:
		case <-timer.C:
		}
		timer.Stop()
		work, cancel := context.WithTimeout(ctx, 5*time.Minute)
		err := c.refreshGrownTitleStats(work)
		cancel()
		if err != nil && ctx.Err() == nil {
			c.log.Warn("refresh catalogue planner statistics", "err", err)
		}
		if !schedule.Wait(ctx, time.Now, 2*time.Minute) {
			return
		}
	}
}

// WakePlannerStats asks the statistics job to look again soon, for a caller
// that just finished building tables or indexes outside a catalogue sync.
func (c *Catalog) WakePlannerStats() { c.wakePlannerStats() }

func (c *Catalog) wakePlannerStats() {
	select {
	case c.plannerStatsWake <- struct{}{}:
	default:
	}
}

func (c *Catalog) refreshGrownTitleStats(ctx context.Context) error {
	// Inspect the season index independently. A movie-heavy catalogue can
	// gain many shows without changing its total row count by SQLite's 10x.
	for _, subset := range []struct{ index, where string }{
		{"catalog_titles_sort", ""},
		{"catalog_season_added_asc", " WHERE type='season' AND adult=0"},
	} {
		var estimate int64
		err := c.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT CAST(stat AS INTEGER) FROM sqlite_stat1 WHERE tbl='catalog_titles' AND idx=?),0)`, subset.index).Scan(&estimate)
		if err != nil {
			return err
		}
		var grew bool
		limit := estimate + max(512, estimate/4) // less than a wake-up of upsertMany stands for
		err = c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_titles`+c.indexedBy(subset.index)+subset.where+` LIMIT 1 OFFSET ?)`, limit).Scan(&grew)
		if err != nil {
			return err
		}
		if grew {
			// Sampling a type-leading index produces misleading cardinalities.
			// AnalyzeFull copies large tables and only publishes their stats.
			if err := store.AnalyzeFull(ctx, c.db, "catalog_titles"); err != nil {
				return err
			}
			c.log.Info("refreshed catalogue planner statistics after growth", "index", subset.index, "previous_rows", estimate)
			return nil
		}
	}
	return nil
}
