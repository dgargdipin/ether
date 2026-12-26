package experience

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/store"
)

// receiptPruneBatches bounds one shard visit. The app visits each shard once
// per 64 sweep ticks; a full visit drains 40 batches of HeaderBatchMax.
const receiptPruneBatches = 40

// PruneReceiptShard retires expired receipts on one shard, including
// abandoned devices, in HeaderBatchMax-row transactions. It keeps draining
// while a batch comes back full, up to receiptPruneBatches or ctx expiry, so a
// heavy viewer's backlog clears in one visit. The header DELETE trigger
// retires typed payloads and claims atomically. Each batch takes the same
// shard lock as issuance before touching either table; live receipts are
// never evicted to recover capacity.
func PruneReceiptShard(ctx context.Context, db *sql.DB, now time.Time, shard int64) (int64, error) {
	if db == nil || now.UnixMilli() <= 0 || shard < 0 || shard >= capability.HeaderShardCount {
		return 0, errors.New("experience: invalid receipt maintenance scope")
	}
	if shard == 0 {
		if _, err := store.PruneBatchedIfAny(ctx, db, `SELECT 1 FROM experience_receipt_token_claims WHERE expires<=?`, []any{now.Unix()},
			`DELETE FROM experience_receipt_token_claims WHERE (digest,action) IN (SELECT digest,action FROM experience_receipt_token_claims WHERE expires<=? ORDER BY expires LIMIT ?)`, now.Unix()); err != nil {
			return 0, err
		}
	}
	cutoff := now.UnixMilli()
	var hasExpired bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM capability_headers WHERE namespace=? AND shard=? AND expires<=?)`, ReceiptCapabilityNamespace, shard, cutoff).Scan(&hasExpired); err != nil {
		return 0, err
	}
	if !hasExpired {
		return 0, nil
	}
	var total int64
	for range receiptPruneBatches {
		n, err := pruneReceiptBatch(ctx, db, cutoff, shard)
		total += n
		if err != nil || n < capability.HeaderBatchMax || ctx.Err() != nil {
			return total, err
		}
	}
	return total, nil
}

func pruneReceiptBatch(ctx context.Context, db *sql.DB, cutoff, shard int64) (int64, error) {
	ctx = store.MaintenanceWrite(ctx)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// Any positive viewer on this shard selects the same lock across surfaces.
	scope := capability.HeaderScope{Namespace: ReceiptCapabilityNamespace, ViewerID: shard + capability.HeaderShardCount, Surface: "maintenance"}
	if err = capability.LockHeaderScopeInTx(ctx, db, tx, scope); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM capability_headers WHERE namespace=? AND shard=? AND expires<=? AND digest IN (SELECT digest FROM capability_headers WHERE namespace=? AND shard=? AND expires<=? ORDER BY expires,digest LIMIT ?)`, ReceiptCapabilityNamespace, shard, cutoff, ReceiptCapabilityNamespace, shard, cutoff, capability.HeaderBatchMax)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}
