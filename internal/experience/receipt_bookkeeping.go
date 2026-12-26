package experience

import (
	"context"
	"database/sql"
	"fmt"
	"sort"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/store"
)

const receiptBookkeepingKind = "experience 2 receipts"

type pendingReceipt struct {
	expires, generation         int64
	kind, id, purpose, snapshot string
	rank                        int
}

type pendingReceiptBatch struct {
	scope    rowVisitScope
	receipts map[string]pendingReceipt
	expires  int64
}

func (s *Receipts) queueReceiptBatch(ctx context.Context, scope rowVisitScope, pending map[string]pendingReceipt, publish func(context.Context, *sql.Tx, evictionPlan, bool) error) (bool, error) {
	now := s.opts.Now().Unix()
	var reserved int
	var keys []string
	for key, value := range store.PendingBookkeepingValues(s.opts.DB, receiptBookkeepingKind) {
		batch := value.(*pendingReceiptBatch)
		// Quota is shared by protocols using the same viewer and device.
		if batch.scope.viewer == scope.viewer && batch.scope.device == scope.device && batch.expires > now {
			reserved += len(batch.receipts)
			keys = append(keys, key)
		}
	}
	var live int
	if err := s.opts.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM experience_receipts WHERE viewer_id=? AND device_id=? AND expires>?`, scope.viewer, scope.device, now).Scan(&live); err != nil {
		return false, err
	}
	if live+reserved+len(pending) <= s.opts.MaxPerDevice {
		var expires int64
		for _, receipt := range pending {
			expires = receipt.expires
			break
		}
		s.issueSequence++
		if store.QueueBookkeeping(s.opts.DB, store.BookkeepingKey{Kind: receiptBookkeepingKind, ID: fmt.Sprintf("%020d", s.issueSequence)}, store.BookkeepingWrite{
			ObservedAt: now,
			Value:      &pendingReceiptBatch{scope: scope, receipts: pending, expires: expires},
			Apply: func(ctx context.Context, tx *sql.Tx) error {
				return publish(ctx, tx, evictionPlan{}, true)
			},
		}) {
			return true, nil
		}
	}
	// Capacity recovery still needs a definitive response: a device with
	// no evictable authority must receive its retry time before publication.
	// Publish outstanding authority before selecting the eviction victims.
	sort.Strings(keys)
	flush := make([]store.BookkeepingKey, 0, len(keys))
	for _, key := range keys {
		flush = append(flush, store.BookkeepingKey{Kind: receiptBookkeepingKind, ID: key})
	}
	return false, store.FlushBookkeeping(ctx, s.opts.DB, flush)
}

func (s *Receipts) pendingInteraction(hash string, scope rowVisitScope) (pendingReceipt, store.BookkeepingKey, bool) {
	for key, value := range store.PendingBookkeepingValues(s.opts.DB, receiptBookkeepingKind) {
		batch := value.(*pendingReceiptBatch)
		if batch.scope == scope {
			if receipt, ok := batch.receipts[hash]; ok {
				return receipt, store.BookkeepingKey{Kind: receiptBookkeepingKind, ID: key}, true
			}
		}
	}
	return pendingReceipt{}, store.BookkeepingKey{}, false
}

// Expired authority never contributes to admission. Let the shared writer
// clean it up after synchronous publication, under the same shard and
// device locks used for issuance.
func (s *Receipts) queueReceiptSweep(viewer int64, device string, protocol core.Protocol) {
	now := s.opts.Now().Unix()
	lock := fmt.Sprintf("experience:receipts:%d:%s", viewer, device)
	store.QueueBookkeeping(s.opts.DB, store.BookkeepingKey{Kind: "experience receipt cleanup", ID: lock}, store.BookkeepingWrite{
		ObservedAt: now,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			scope := capability.HeaderScope{Namespace: ReceiptCapabilityNamespace, ViewerID: viewer, Surface: string(protocol), DeviceID: device}
			if err := capability.LockHeaderScopeInTx(ctx, s.opts.DB, tx, scope); err != nil {
				return err
			}
			if err := store.LockKey(ctx, store.DialectOf(s.opts.DB), tx, lock); err != nil {
				return err
			}
			return s.sweepExpired(ctx, tx, viewer, device, now)
		},
	})
}
