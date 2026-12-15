package experience

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"github.com/braedonsaunders/ether/internal/handles/capability"
)

// ReceiptCapabilityNamespace is the shared header namespace for experience
// receipts. It is not the ticket namespace and it is not an authority.
const ReceiptCapabilityNamespace = "experience.receipt"

// Receipt admission uses the common bounded header store; domain payload and
// policy remain here. Both are committed and retired together.
const receiptPerScope = 100000
const receiptPerShard = 400000

func receiptExpiresMillis(expiresUnix int64) (int64, error) {
	if expiresUnix <= 0 || expiresUnix > math.MaxInt64/1000 {
		return 0, ErrReceipt
	}
	return expiresUnix * 1000, nil
}

func chunkDigests(in []string, size int) [][]string {
	if size <= 0 || len(in) == 0 {
		return nil
	}
	out := make([][]string, 0, (len(in)+size-1)/size)
	for i := 0; i < len(in); i += size {
		j := i + size
		if j > len(in) {
			j = len(in)
		}
		out = append(out, in[i:j])
	}
	return out
}

func (s *Receipts) bindHeaders(ctx context.Context, tx *sql.Tx, headers []capability.Header) error {
	if s.opts.bindHeaders != nil {
		return s.opts.bindHeaders(ctx, tx, headers)
	}
	// An expired receipt authorizes nothing and maintenance drains it, so only
	// live receipts are charged; the admission trigger counts the same way.
	return tagReceiptCapacity(capability.AdmitPageHeadersInTx(ctx, s.opts.DB, tx, headers, capability.Limits{PerScope: receiptPerScope, PerShard: receiptPerShard, LiveAfterMillis: s.opts.Now().Unix() * 1000}))
}

func (s *Receipts) dropHeaders(ctx context.Context, tx *sql.Tx, scope capability.HeaderScope, digests []string) error {
	if s.opts.dropHeaders != nil {
		return s.opts.dropHeaders(ctx, tx, scope, digests)
	}
	return capability.DropHeadersInTx(ctx, tx, scope, digests)
}

// sweepExpired removes expired authority rows for the locked viewer and device.
// Header drops name only those digests, so an orphan or foreign header cannot
// change the quota and a drop failure rolls the delete back.
func (s *Receipts) sweepExpired(ctx context.Context, tx *sql.Tx, viewer int64, device string, now int64) error {
	// Recheck outer scope and expiry after any wait on an old writer's row.
	// At most 128 expired authority rows and their mirrors are touched per issue.
	const cleanupMax = 128
	if s.opts.beforeSweep != nil {
		s.opts.beforeSweep(tx)
	}
	var expired bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM experience_receipts WHERE viewer_id=? AND device_id=? AND expires<=?)`, viewer, device, now).Scan(&expired); err != nil {
		return err
	}
	if !expired {
		return nil
	}
	query := `DELETE FROM experience_receipts WHERE viewer_id=? AND device_id=? AND expires<=? AND hash IN (SELECT hash FROM experience_receipts WHERE viewer_id=? AND device_id=? AND expires<=? ORDER BY expires,hash LIMIT ?)`
	args := []any{viewer, device, now, viewer, device, now, cleanupMax}
	rows, err := tx.QueryContext(ctx, query+` RETURNING hash, protocol`, args...)
	if err != nil {
		return err
	}
	grouped := map[string][]string{}
	for rows.Next() {
		var hash, surface string
		if err = rows.Scan(&hash, &surface); err != nil {
			rows.Close()
			return err
		}
		grouped[surface] = append(grouped[surface], hash)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for surface, digests := range grouped {
		for _, part := range chunkDigests(digests, capability.HeaderBatchMax) {
			if err = s.dropHeaders(ctx, tx, capability.HeaderScope{
				Namespace: ReceiptCapabilityNamespace,
				ViewerID:  viewer,
				Surface:   surface,
				DeviceID:  device,
			}, part); err != nil {
				return err
			}
		}
	}
	return nil
}

// tagReceiptCapacity names the receipt-relay quota that refused an admission.
// Other errors, and nil, pass through unchanged.
func tagReceiptCapacity(err error) error {
	var capacity *capability.CapacityError
	if errors.As(err, &capacity) && capacity.Domain == "" {
		tagged := *capacity
		tagged.Domain = "receipt-relay"
		return &tagged
	}
	return err
}
