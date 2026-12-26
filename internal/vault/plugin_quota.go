package vault

import (
	"context"
	"database/sql"
	"errors"
)

const pluginNZBCapBytes int64 = 2 << 30
const pluginNZBKeyFilter = `key LIKE '` + pluginNZBKeyPrefix + `%'`
const pluginNZBKeyPredicate = `r.` + pluginNZBKeyFilter
const pluginQuotaCTEs = `quota_entries AS (
	SELECT r.key,r.len AS bytes FROM vault_releases r
	WHERE r.dead=0 AND ` + pluginNZBKeyPredicate + `
)`

func pluginQuotaBytes(ctx context.Context, tx *sql.Tx) (int64, error) {
	var total int64
	err := tx.QueryRowContext(ctx, `WITH `+pluginQuotaCTEs+`
		SELECT COALESCE(SUM(bytes),0) FROM quota_entries`).Scan(&total)
	return total, err
}

func (v *library) evictPluginQuota(ctx context.Context, tx *sql.Tx, requireFit bool, keep ...Key) error {
	total, err := pluginQuotaBytes(ctx, tx)
	if err != nil || total <= pluginNZBCapBytes {
		return err
	}
	pinned, err := v.retainedIDs(ctx, tx, keep...)
	if err != nil {
		return err
	}
	if err := v.evictQuotaRecords(ctx, tx, pluginQuotaCTEs, "r.last_used,r.key", string(pinned), total-pluginNZBCapBytes); err != nil || !requireFit {
		return err
	}
	// A plugin write must fit even when remaining records are protected.
	total, err = pluginQuotaBytes(ctx, tx)
	if err == nil && total > pluginNZBCapBytes {
		return errors.New("vault: plugin NZB storage is full")
	}
	return err
}
