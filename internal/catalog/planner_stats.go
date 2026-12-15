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

// RunPlannerStats repairs old estimates after the listener starts, then after
// large imports or on a timer. Daily database maintenance can wait for an
// owner-approved window; new TV rows need usable estimates before then.
func (c *Catalog) RunPlannerStats(ctx context.Context) {
	if store.DialectOf(c.db) != store.SQLite || c.plannerStatsWake == nil {
		return
	}
	for ctx.Err() == nil {
		work, cancel := context.WithTimeout(ctx, 5*time.Minute)
		err := c.refreshGrownTitleStats(work)
		cancel()
		if err != nil && ctx.Err() == nil {
			c.log.Warn("refresh catalogue planner statistics", "err", err)
		}
		if !schedule.Wait(ctx, time.Now, 2*time.Minute) {
			return
		}
		timer := time.NewTimer(13 * time.Minute)
		select {
		case <-ctx.Done():
		case <-c.plannerStatsWake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

func (c *Catalog) wakePlannerStats() {
	select {
	case c.plannerStatsWake <- struct{}{}:
	default:
	}
}

func (c *Catalog) refreshGrownTitleStats(ctx context.Context) error {
	if c.tier.hintsOff.Load() {
		return nil
	}
	// Inspect the season index independently. A movie-heavy catalogue can
	// gain many shows without changing its total row count by SQLite's 10x.
	for _, subset := range []struct{ index, where string }{
		{"catalog_titles_show", ""},
		{"catalog_titles_show_seasons", " WHERE type='season'"},
	} {
		var estimate int64
		err := c.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT CAST(stat AS INTEGER) FROM sqlite_stat1 WHERE tbl='catalog_titles' AND idx=?),0)`, subset.index).Scan(&estimate)
		if err != nil {
			return err
		}
		var grew bool
		limit := estimate + max(1024, estimate/4)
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
