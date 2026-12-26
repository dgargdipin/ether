package newznab

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// budgetRetentionDays is how many days of per-indexer hit/grab counters are
// kept. Budgets only ever read today's row; a month of history is plenty for
// the admin UI and debugging.
const budgetRetentionDays = 35

// Prune removes old budget and usage rows and expired search results in
// the maintenance pass.
func (m *Manager) Prune(ctx context.Context) (int64, error) {
	if m.db == nil {
		return 0, nil
	}
	now := time.Now
	if m.opts.Now != nil {
		now = m.opts.Now
	}
	t := now()
	if err := reapBudgetLeases(ctx, m.db, t); err != nil {
		return 0, err
	}
	cutoff := t.UTC().AddDate(0, 0, -budgetRetentionDays).Format("2006-01-02")
	res, err := m.db.ExecContext(ctx, `DELETE FROM newznab_budget WHERE day<?`, cutoff)
	if err != nil {
		return 0, err
	}
	total, _ := res.RowsAffected()
	res, err = m.db.ExecContext(ctx, `DELETE FROM newznab_quota_usage WHERE day<?`, cutoff)
	if err != nil {
		return total, err
	}
	n, _ := res.RowsAffected()
	total += n
	res, err = m.db.ExecContext(ctx, `DELETE FROM newznab_usage WHERE day<?`, cutoff)
	if err != nil {
		return total, err
	}
	n, _ = res.RowsAffected()
	total += n
	res, err = m.db.ExecContext(ctx, `DELETE FROM newznab_identity_usage WHERE day<?`, cutoff)
	if err != nil {
		return total, err
	}
	n, _ = res.RowsAffected()
	total += n
	res, err = m.db.ExecContext(ctx, `DELETE FROM newznab_request_usage WHERE at<=?`, t.Add(-24*time.Hour).Unix())
	if err != nil {
		return total, err
	}
	n, _ = res.RowsAffected()
	total += n
	n, err = store.PruneBatched(ctx, m.db, `DELETE FROM newznab_cache WHERE cache_key IN
		(SELECT cache_key FROM newznab_cache WHERE expires_at<? ORDER BY expires_at LIMIT ?)`, t.Unix())
	total += n
	if err != nil {
		return total, err
	}
	n, err = store.PruneBatched(ctx, m.db, `DELETE FROM newznab_nzb_refusals WHERE (indexer_id,release_id) IN
		(SELECT indexer_id,release_id FROM newznab_nzb_refusals WHERE retry_at<=? ORDER BY retry_at LIMIT ?)`, t.Unix())
	total += n
	if err != nil {
		return total, err
	}
	n, err = pruneFetches(ctx, m.db, t)
	return total + n, err
}
