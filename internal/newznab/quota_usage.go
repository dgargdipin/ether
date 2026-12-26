package newznab

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/store"
)

// A report replaces the earlier estimate. Between reports, requests made by
// Ether are added to the service's count. The UTC date bounds the lifetime of
// an estimate when the service gives no reset time for its own window.
type quotaUsage struct {
	endpoint, day string
	at            time.Time
	used, local   int
}

func (q quotaUsage) estimate(endpoint, day string, local int) int {
	if q.endpoint == endpoint && q.day == day {
		return q.used + max(0, local-q.local)
	}
	return local
}

func (c *Client) rememberReportedUsage(ctx context.Context, report quotaObservation) {
	if report.apiUsed == nil && report.grabUsed == nil {
		return
	}
	day := report.at.UTC().Format("2006-01-02")
	id, endpoint := report.endpoint.id, report.endpoint.fingerprint
	if c.db == nil {
		c.budgetMu.Lock()
		defer c.budgetMu.Unlock()
		var local memBudget
		if c.mem.day == day {
			local = c.mem
		}
		if report.apiUsed != nil && !report.at.Before(c.memAPIUsage.at) {
			c.memAPIUsage = quotaUsage{endpoint, day, report.at, *report.apiUsed, local.hits - local.pendingHits}
		}
		if report.grabUsed != nil && !report.at.Before(c.memGrabUsage.at) {
			c.memGrabUsage = quotaUsage{endpoint, day, report.at, *report.grabUsed, local.grabs - local.pendingGrabs}
		}
		return
	}

	if c.playbackAccounting(ctx) && store.DialectOf(c.db) == store.SQLite {
		// Any deferred lease settlement goes first on the same queue
		// so the observation can include that request in completed usage.
		c.queueUsageJob(func(ctx context.Context) error { return c.persistReportedUsage(ctx, report, id, endpoint, day) })
		return
	}
	if err := c.persistReportedUsage(context.WithoutCancel(ctx), report, id, endpoint, day); err != nil {
		c.log.Warn("could not remember indexer usage", "outcome", logredact.ErrorKind(err))
	}
}

func (c *Client) persistReportedUsage(ctx context.Context, report quotaObservation, id, endpoint, day string) error {
	wctx, cancel := context.WithTimeout(ctx, learnedLimitsTimeout)
	defer cancel()
	for _, metric := range []struct {
		kind, column string
		used         *int
	}{
		{"hit", "hits", report.apiUsed},
		{"grab", "grabs", report.grabUsed},
	} {
		if metric.used == nil {
			continue
		}
		// Snapshot completed requests atomically with the observation.
		// Requests still in flight hold a slot, but haven't been billed yet.
		local := metric.column + "-pending_" + metric.column
		_, err := c.db.ExecContext(wctx, `
			INSERT INTO newznab_quota_usage(indexer_id, endpoint, kind, day, observed_at, used, local_used)
			VALUES(?, ?, ?, ?, ?, ?, COALESCE((SELECT `+local+` FROM newznab_budget WHERE indexer_id=? AND day=?), 0))
			ON CONFLICT(indexer_id, endpoint, kind) DO UPDATE SET
			  day=excluded.day, observed_at=excluded.observed_at, used=excluded.used, local_used=excluded.local_used
			WHERE excluded.observed_at >= newznab_quota_usage.observed_at`,
			id, endpoint, metric.kind, day, report.at.UnixNano(), *metric.used, id, day)
		if err != nil {
			return err
		}
	}
	return nil
}
