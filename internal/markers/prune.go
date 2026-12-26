package markers

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// Retention finds rows by age.
	store.Register("markers", 4, `
CREATE INDEX markers_cache_expires ON markers_cache(expires_at);
CREATE INDEX markers_plugin_cache_expires ON markers_plugin_cache(expires_at);`)
	store.Register("markers_breaks", 4, `
CREATE INDEX markers_breaks_cache_analyzed ON markers_breaks_cache(analyzed_at);
CREATE INDEX markers_breaks_observed_updated ON markers_breaks_observed(updated_at);`)
	store.RegisterAfter("markers_retention", "markers")
	store.Register("markers_retention", 1, `CREATE INDEX markers_refresh_queue_played ON markers_refresh_queue(last_played);`)
	// Marker plugins are asked on playback only. Older nodes still use the queue.
	store.Register("markers_retention", 2, `SELECT 1;`)
	// Restore the table at open for older writers, even when the original
	// version 2 dropped it. An existing queue keeps all its rows.
	store.Register("markers_retention", 3, `
CREATE TABLE IF NOT EXISTS markers_refresh_queue(rating_key INTEGER NOT NULL,runtime_ms INTEGER NOT NULL,last_played INTEGER NOT NULL,PRIMARY KEY(rating_key,runtime_ms));`)
	// Build a missing index after listening, including on databases that
	// already recorded version 3. Legacy queries can run while it builds.
	store.Register("markers_retention", 4, `CREATE INDEX IF NOT EXISTS markers_refresh_queue_played ON markers_refresh_queue(last_played);`)
}

const (
	// BreakRetention is how long an act-break analysis or playout
	// observation is kept. A release that has not been analysed or aired
	// for this long is analysed again before its next airing (pre-air
	// Analyze decodes on a cache miss, inside the daily scan budget).
	BreakRetention = 180 * 24 * time.Hour
	// BreakBudgetRetention is how long a day's scan-budget row is kept;
	// only today's row is ever read.
	BreakBudgetRetention = 30 * 24 * time.Hour
)

// Prune deletes expired rows from the remote-lookup caches (markers_cache,
// markers_plugin_cache), act-break analyses and observations older than
// BreakRetention, and scan-budget days older than BreakBudgetRetention.
func (s *Service) Prune(ctx context.Context) (int64, error) {
	if s.o.DB == nil {
		return 0, nil
	}
	now := s.o.Now()
	breaks := now.Add(-BreakRetention).Unix()
	var total int64
	for _, q := range []struct {
		del string
		arg any
	}{
		{`DELETE FROM markers_cache WHERE (rating_key,runtime_ms) IN (SELECT rating_key,runtime_ms FROM markers_cache WHERE expires_at<=? ORDER BY expires_at LIMIT ?)`, now.Unix()},
		{`DELETE FROM markers_plugin_cache WHERE (rating_key,runtime_ms,source) IN (SELECT rating_key,runtime_ms,source FROM markers_plugin_cache WHERE expires_at<=? ORDER BY expires_at LIMIT ?)`, now.Unix()},
		{`DELETE FROM markers_breaks_cache WHERE (release_key,version) IN (SELECT release_key,version FROM markers_breaks_cache WHERE analyzed_at<? ORDER BY analyzed_at LIMIT ?)`, breaks},
		{`DELETE FROM markers_breaks_observed WHERE (release_key,version) IN (SELECT release_key,version FROM markers_breaks_observed WHERE updated_at<? ORDER BY updated_at LIMIT ?)`, breaks},
		// day is a UTC YYYY-MM-DD string, so it orders as text.
		{`DELETE FROM markers_breaks_budget WHERE day IN (SELECT day FROM markers_breaks_budget WHERE day<? ORDER BY day LIMIT ?)`, now.UTC().Add(-BreakBudgetRetention).Format("2006-01-02")},
	} {
		n, err := store.PruneBatched(ctx, s.o.DB, q.del, q.arg)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}
