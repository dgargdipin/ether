package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

func init() {
	// Catalogue evidence writes use the policy fence even in binaries that
	// do not link the availability service. Keep the original migration ID.
	Register("availability", 13, `CREATE TABLE availability_feed_generation_upgrades (version INTEGER PRIMARY KEY);`)
}

const (
	AvailabilityPolicyVersion = 2
	AvailabilityPolicyPrefix  = "gate-v4:"
)

var AvailabilityFeedUpgradeLock = LockHash("availability:feed-generation-upgrade")
var ErrAvailabilityPolicyChanged = errors.New("availability policy changed during the upgrade")

// NeedsAvailabilityPolicyFence reports whether a write needs to check for
// cutover in a transaction. Live gate-v4 stamps are issued only after the
// relabel commits and the node enters FeedUpgradeComplete. The relabel reads
// legacy policies and claims a one-way marker before writing any rows.
func NeedsAvailabilityPolicyFence(db *sql.DB, policy string) bool {
	return DialectOf(db) == Postgres && !strings.HasPrefix(policy, AvailabilityPolicyPrefix)
}

// GuardAvailabilityPolicyWrite rejects legacy writes captured before cutover,
// including work captured before this node noticed a peer's migration. The
// relabel takes the exclusive lock through commit.
func GuardAvailabilityPolicyWrite(ctx context.Context, db *sql.DB, tx *sql.Tx, policy string) error {
	if !NeedsAvailabilityPolicyFence(db, policy) {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(CAST(? AS BIGINT))`, AvailabilityFeedUpgradeLock); err != nil {
		return err
	}
	var migrated bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM availability_feed_generation_upgrades WHERE version=?)`, AvailabilityPolicyVersion).Scan(&migrated); err != nil {
		return err
	}
	if migrated {
		return ErrAvailabilityPolicyChanged
	}
	return nil
}
