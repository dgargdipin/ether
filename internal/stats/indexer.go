package stats

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("stats", 2, `CREATE TABLE stats_indexer_days(indexer TEXT NOT NULL,day TEXT NOT NULL,searches INTEGER NOT NULL DEFAULT 0,successes INTEGER NOT NULL DEFAULT 0,grabs INTEGER NOT NULL DEFAULT 0,grab_success INTEGER NOT NULL DEFAULT 0,budgets INTEGER NOT NULL DEFAULT 0,latency_ms INTEGER NOT NULL DEFAULT 0,age_seconds INTEGER NOT NULL DEFAULT 0,age_samples INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(indexer,day));`)
	store.Register("stats", 13, `ALTER TABLE stats_indexer_days ADD COLUMN requests INTEGER NOT NULL DEFAULT 0;ALTER TABLE stats_indexer_days ADD COLUMN cache_hits INTEGER NOT NULL DEFAULT 0;UPDATE stats_indexer_days SET requests=searches+grabs WHERE requests=0 AND (searches>0 OR grabs>0);`)
}

type indexerDay struct {
	indexer, day string
}

type indexerCounts struct {
	requests, cacheHits, searches, successes, grabs, grabSuccess int64
	budgets, latencyMS, ageSeconds, ageSamples                   int64
}

func (c *indexerCounts) add(other indexerCounts) {
	c.requests += other.requests
	c.cacheHits += other.cacheHits
	c.searches += other.searches
	c.successes += other.successes
	c.grabs += other.grabs
	c.grabSuccess += other.grabSuccess
	c.budgets += other.budgets
	c.latencyMS += other.latencyMS
	c.ageSeconds += other.ageSeconds
	c.ageSamples += other.ageSamples
}

// One accumulator stays with each queued key. Drain the current counts
// before writing so events merged during the write have their own replay.
type indexerBatch struct {
	mu      sync.Mutex
	pending indexerCounts
}

func mergeIndexerBatches(old, next *indexerBatch) *indexerBatch {
	old.mu.Lock()
	old.pending.add(next.pending)
	old.mu.Unlock()
	return old
}

func (s *Service) writeIndexerBatch(ctx context.Context, key indexerDay, batch *indexerBatch) error {
	batch.mu.Lock()
	counts := batch.pending
	batch.pending = indexerCounts{}
	batch.mu.Unlock()
	if counts == (indexerCounts{}) {
		return nil
	}
	if err := s.writeIndexerCounts(ctx, key, counts); err != nil {
		batch.mu.Lock()
		batch.pending.add(counts)
		batch.mu.Unlock()
		return err
	}
	return nil
}

func (s *Service) ObserveIndexer(e newznab.Event) {
	if s.indexerWrites != nil {
		key, counts := s.indexerObservation(e)
		if !s.indexerWrites.Enqueue(key, &indexerBatch{pending: counts}) {
			s.opts.Logger.Warn("queue indexer stats: observation queue closed")
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.RecordIndexer(ctx, e); err != nil {
		s.opts.Logger.Warn("record indexer stats", "err", err)
	}
}
func (s *Service) RecordIndexer(ctx context.Context, e newznab.Event) error {
	key, counts := s.indexerObservation(e)
	return s.writeIndexerCounts(ctx, key, counts)
}

func (s *Service) indexerObservation(e newznab.Event) (indexerDay, indexerCounts) {
	if e.At.IsZero() {
		e.At = s.opts.Now()
	}
	var counts indexerCounts
	switch {
	case e.Cached || e.Kind == "cache":
		counts.cacheHits = 1
	case e.BudgetExhausted:
		counts.budgets = 1
	default:
		counts.requests = 1
		switch e.Kind {
		case "search":
			counts.searches = 1
			if e.Success && !e.Empty {
				counts.successes = 1
			}
			counts.latencyMS = e.Duration.Milliseconds()
			if e.AverageAge > 0 {
				counts.ageSeconds = int64(e.AverageAge.Seconds())
				counts.ageSamples = 1
			}
		case "grab":
			counts.grabs = 1
			if e.Success {
				counts.grabSuccess = 1
			}
		}
	}
	return indexerDay{e.Indexer, e.At.UTC().Format("2006-01-02")}, counts
}

func (s *Service) writeIndexerCounts(ctx context.Context, key indexerDay, c indexerCounts) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO stats_indexer_days(indexer,day,requests,cache_hits,searches,successes,grabs,grab_success,budgets,latency_ms,age_seconds,age_samples) VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(indexer,day) DO UPDATE SET requests=stats_indexer_days.requests+excluded.requests,cache_hits=stats_indexer_days.cache_hits+excluded.cache_hits,searches=stats_indexer_days.searches+excluded.searches,successes=stats_indexer_days.successes+excluded.successes,grabs=stats_indexer_days.grabs+excluded.grabs,grab_success=stats_indexer_days.grab_success+excluded.grab_success,budgets=stats_indexer_days.budgets+excluded.budgets,latency_ms=stats_indexer_days.latency_ms+excluded.latency_ms,age_seconds=stats_indexer_days.age_seconds+excluded.age_seconds,age_samples=stats_indexer_days.age_samples+excluded.age_samples`, key.indexer, key.day, c.requests, c.cacheHits, c.searches, c.successes, c.grabs, c.grabSuccess, c.budgets, c.latencyMS, c.ageSeconds, c.ageSamples)
	return err
}

type IndexerUsage struct {
	Indexer     string `json:"indexer"`
	Requests    int64  `json:"requests"`
	CacheHits   int64  `json:"cacheHits"`
	Searches    int64  `json:"searches"`
	Successes   int64  `json:"successes"`
	Grabs       int64  `json:"grabs"`
	GrabSuccess int64  `json:"grabSuccess"`
	Budgets     int64  `json:"budgets"`
	LatencyMS   int64  `json:"latencyMs"`
	AgeSeconds  int64  `json:"ageSeconds"`
	AgeSamples  int64  `json:"ageSamples"`
}

type IndexerActivity struct {
	Searches    int64 `json:"searches"`
	Successes   int64 `json:"successes"`
	Grabs       int64 `json:"grabs"`
	GrabSuccess int64 `json:"grabSuccess"`
	LatencyMS   int64 `json:"latencyMs"`
}

// IndexerActivityThisMonth reads only the named indexer's daily totals.
func (s *Service) IndexerActivityThisMonth(ctx context.Context, indexer string) (IndexerActivity, error) {
	var activity IndexerActivity
	today := s.opts.Now().UTC().Format("2006-01-02")
	err := s.db.QueryRowContext(ctx, `
		SELECT CAST(COALESCE(SUM(searches), 0) AS BIGINT),
		       CAST(COALESCE(SUM(successes), 0) AS BIGINT),
		       CAST(COALESCE(SUM(grabs), 0) AS BIGINT),
		       CAST(COALESCE(SUM(grab_success), 0) AS BIGINT),
		       CAST(COALESCE(SUM(latency_ms), 0) AS BIGINT)
		FROM stats_indexer_days
		WHERE indexer = ? AND day BETWEEN ? AND ?
	`, indexer, today[:7]+"-01", today).
		Scan(&activity.Searches, &activity.Successes, &activity.Grabs, &activity.GrabSuccess, &activity.LatencyMS)
	return activity, err
}

func (s *Service) IndexerMonth(ctx context.Context) ([]IndexerUsage, error) {
	out := []IndexerUsage{}
	rows, err := s.db.QueryContext(ctx, `SELECT indexer,CAST(SUM(CASE WHEN requests>=searches+grabs THEN requests ELSE searches+grabs END) AS BIGINT),CAST(SUM(cache_hits) AS BIGINT),CAST(SUM(searches) AS BIGINT),CAST(SUM(successes) AS BIGINT),CAST(SUM(grabs) AS BIGINT),CAST(SUM(grab_success) AS BIGINT),CAST(SUM(budgets) AS BIGINT),CAST(SUM(latency_ms) AS BIGINT),CAST(SUM(age_seconds) AS BIGINT),CAST(SUM(age_samples) AS BIGINT) FROM stats_indexer_days WHERE day>=? GROUP BY indexer`, s.opts.Now().UTC().Format("2006-01")+"-01")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var v IndexerUsage
		if err := rows.Scan(&v.Indexer, &v.Requests, &v.CacheHits, &v.Searches, &v.Successes, &v.Grabs, &v.GrabSuccess, &v.Budgets, &v.LatencyMS, &v.AgeSeconds, &v.AgeSamples); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
